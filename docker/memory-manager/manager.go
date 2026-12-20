package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Policy struct {
	Idle       int `json:"idle_seconds"`
	ComfyIdle  int `json:"comfy_idle_seconds"`
	Reserve    int `json:"reserve_mib"`
	ParkModels int `json:"park_models"`
	ParkMiB    int `json:"park_mib"`
	RAMFloor   int `json:"ram_floor_mib"`
}

func (p Policy) valid() bool {
	return p.Idle >= 0 && p.Idle <= 604800 && p.ComfyIdle >= 0 && p.ComfyIdle <= 604800 && p.Reserve >= 0 && p.Reserve <= 1<<24 && p.ParkModels >= 0 && p.ParkModels <= 128 && p.ParkMiB >= 0 && p.ParkMiB <= 1<<24 && p.RAMFloor >= 0 && p.RAMFloor <= 1<<24
}

type manager struct {
	// A single GPU lane. Keep it through the last streamed byte, never for
	// metadata, WebSockets, dashboard reads or the space between agent turns.
	lane       chan struct{}
	waiting    atomic.Int32
	published  atomic.Value
	services   atomic.Value
	dir        string
	enrolled   []enrollment
	routers    sync.Map
	recheck    chan struct{}
	memory     func() (Memory, error)
	backends   []*backend
	policy     Policy
	policyFile string
	slots      []snapshot
	paused     bool
	notice     string
	resuming   *snapshot
}

func newManager(bs []*backend, p Policy) *manager {
	m := &manager{recheck: make(chan struct{}, 1), lane: make(chan struct{}, 1), memory: readMemory, backends: bs, policy: p}
	m.publish()
	return m
}
func (m *manager) enter(ctx context.Context) error {
	if m.waiting.Add(1) > 32 {
		m.waiting.Add(-1)
		return errors.New("GPU queue full")
	}
	defer m.waiting.Add(-1)
	select {
	case m.lane <- struct{}{}:
		if ctx.Err() != nil {
			<-m.lane
			return ctx.Err()
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (m *manager) leave() { m.publish(); <-m.lane }
func (m *manager) publish() {
	rows := []map[string]any{}
	committed := 0
	for _, b := range m.backends {
		if b.resident || b.state == "loading" {
			committed += b.peak(b.current())
		}
		models := []string{b.Model}
		if b.multi() {
			for id := range b.Peaks {
				if id != b.Model {
					models = append(models, id)
				}
			}
			sort.Strings(models[1:])
		}
		endpoint, native, runtime := b.connection()
		rows = append(rows, map[string]any{
			"endpoint": endpoint, "native_endpoint": native, "runtime": runtime,
			"name": b.Name, "model": b.current(), "models": models,
			"state": b.state, "active": b.state == "busy", "peak_mib": b.peak(b.current()),
			"can_load":   !m.paused && b.Name != "comfyui" && (!b.resident || len(models) > 1),
			"parked_mib": m.parked(b), "can_park": b.Slots != "", "error": b.err,
		})
	}
	m.published.Store(map[string]any{"committed_mib": committed, "backends": rows, "policy": m.policy, "notice": m.notice, "paused": m.paused, "parked_mib": m.parked(nil), "reserve_mib": m.policy.Reserve})
}
func (m *manager) status() map[string]any {
	data := map[string]any{}
	for k, v := range m.published.Load().(map[string]any) {
		data[k] = v
	}
	data["waiting"] = m.waiting.Load()
	data["services"] = m.services.Load()
	data["service_control"] = m.hasControl()
	mem, err := m.memory()
	if err != nil {
		data["notice"] = "Telemetry unavailable; admissions stopped: " + err.Error()
		return data
	}
	data["total_mib"] = mem.Total
	data["used_mib"] = mem.Used
	data["available_mib"] = max(0, mem.Total-mem.Used-data["reserve_mib"].(int))
	data["ram_free_mib"] = mem.RAMFree
	return data
}
func (m *manager) updatePolicy(p Policy) error {
	if !p.valid() {
		return errors.New("policy out of range")
	}
	if m.policyFile != "" {
		raw, _ := json.MarshalIndent(p, "", "  ")
		tmp := m.policyFile + ".tmp"
		if err := os.WriteFile(tmp, raw, 0600); err != nil {
			return err
		}
		if err := os.Rename(tmp, m.policyFile); err != nil {
			return err
		}
	}
	m.policy = p
	return m.trim()
}
func sameModel(b *backend, a, c string) bool {
	return a == c || b.Name == "ollama" && strings.TrimSuffix(a, ":latest") == strings.TrimSuffix(c, ":latest")
}
func (m *manager) discover(ctx context.Context, b *backend) error {
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ids, err := b.loaded(check)
	if err != nil {
		b.err = err.Error()
		b.state = "unknown"
		return err
	}
	b.err = ""
	if len(ids) > 1 {
		b.state = "unknown"
		b.err = "multiple resident models; release before switching"
		return errors.New(b.err)
	}
	if len(ids) == 0 {
		b.resident = false
		b.state = "unloaded"
		return nil
	}
	if !b.resident || !sameModel(b, b.model, ids[0]) {
		b.last = time.Now()
	}
	b.model = ids[0]
	b.resident = true
	b.state = "ready"
	return nil
}
func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
func (m *manager) evict(ctx context.Context, b *backend) error {
	if b.Name == "comfyui" {
		busy, err := b.queue(ctx)
		if err != nil {
			return err
		}
		if busy {
			return errors.New("ComfyUI is busy")
		}
	}
	if !b.resident {
		return nil
	}
	b.state = "unloading"
	m.publish()
	m.park(ctx, b)
	if err := b.switchModel(ctx, b.model, false); err != nil {
		b.state = "unknown"
		b.err = err.Error()
		return err
	}
	// /models/unload and /free can acknowledge before memory is released.
	if b.Name != "comfyui" {
		for {
			ids, err := b.loaded(ctx)
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			if err = wait(ctx, 250*time.Millisecond); err != nil {
				return err
			}
		}
	} else if err := wait(ctx, 500*time.Millisecond); err != nil {
		return err
	}
	b.state = "unloaded"
	b.workflowMiB = 0
	b.resident = false
	b.err = ""
	m.publish()
	return nil
}
func (m *manager) fits(b *backend, id string, need int) (bool, error) {
	mem, err := m.memory()
	if err != nil {
		return false, err
	}
	if mem.RAMFree < m.policy.RAMFloor {
		return false, errors.New("host RAM below safety floor")
	}
	if b.peak(id)+m.policy.Reserve > mem.Total {
		return false, errors.New("model peak plus reserve exceeds physical VRAM")
	}
	sum := b.peak(id) + m.policy.Reserve
	for _, v := range m.backends {
		if v != b && v.resident {
			if v.peak(v.model) == 0 {
				return false, nil
			}
			sum += v.peak(v.model)
		}
	}
	return sum <= mem.Total && mem.Total-mem.Used >= need+m.policy.Reserve, nil
}
func (m *manager) prepare(ctx context.Context, b *backend, id string) error {
	if m.paused {
		return errors.New("GPU admission paused")
	}
	need := b.peak(id)
	if need <= 0 {
		return errors.New("model has no configured VRAM budget")
	}
	// A restart or failed poll can leave a submitted workflow outside the lane.
	for _, v := range m.backends {
		if v.Name == "comfyui" && v.resident && (v.state == "busy" || v.state == "unknown") {
			busy, err := v.queue(ctx)
			if err != nil {
				return err
			}
			if busy {
				return errors.New("ComfyUI is busy")
			}
			v.state = "ready"
		}
	}
	for _, slot := range m.slots {
		if slot.b == b && slot.model == id {
			m.resuming = &slot
			defer func() { m.resuming = nil }()
			break
		}
	}
	if err := m.discover(ctx, b); err != nil {
		return err
	}
	m.notice = ""
	same := b.resident && sameModel(b, b.model, id)
	if same {
		need = 0
		// The next workflow can be much larger than the last one. Only
		// credit the measured retained portion of the workflow reservation.
		if b.Name == "comfyui" {
			need = max(0, b.peak(id)-b.workflowMiB)
		}
	}
	if _, err := m.fits(b, id, need); err != nil {
		return err
	}
	if b.resident && !same {
		if err := m.evict(ctx, b); err != nil {
			return err
		}
	}
	// Cold workloads may coexist only if all resident peak reservations fit.
	// External allocations are included independently by the physical free check.
	others := []*backend{}
	for _, v := range m.backends {
		if v != b && v.resident {
			others = append(others, v)
		}
	}
	sort.SliceStable(others, func(i, j int) bool { return others[i].last.Before(others[j].last) })
	for _, v := range others {
		ok, err := m.fits(b, id, need)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		if err = m.evict(ctx, v); err != nil {
			return err
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		ok, err := m.fits(b, id, need)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("insufficient free VRAM for %s plus reserve", id)
		}
		if err = wait(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	if !b.resident {
		b.model = id
		b.state = "loading"
		m.publish()
		// Native Ollama requests load on first use (including embedding-only models).
		if b.Name != "comfyui" && b.Name != "ollama" {
			// Do not release the lane in the middle of an asynchronous cold
			// start just because the original HTTP client disconnected.
			loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			defer cancel()
			if err := b.switchModel(loadCtx, id, true); err != nil {
				b.state = "unknown"
				b.err = err.Error()
				return err
			}
			b.resident = true // reserve even if the status poll fails
			ids, err := b.loaded(loadCtx)
			if err != nil || len(ids) != 1 || !sameModel(b, id, ids[0]) {
				if err == nil {
					err = errors.New("backend did not load requested model")
				}
				b.state = "unknown"
				b.err = err.Error()
				return err
			}
			m.restore(loadCtx, b)
		}
	}
	b.last = time.Now()
	b.state = "ready"
	return nil
}
func (m *manager) action(ctx context.Context, action, name, model string) error {
	if err := m.enter(ctx); err != nil {
		return err
	}
	defer m.leave()
	switch action {
	case "pause":
		m.paused = true
		return nil
	case "resume":
		m.notice = ""
		m.paused = false
		return nil
	case "drop-all":
		for len(m.slots) > 0 {
			if err := m.discard(len(m.slots) - 1); err != nil {
				return err
			}
		}
		m.notice = "Cleared saved RAM contexts"
		return nil
	case "release":
		var errs []error
		for _, b := range m.backends {
			if err := m.release(ctx, b); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	for _, b := range m.backends {
		if b.Name != name {
			continue
		}
		switch action {
		case "unload":
			return m.release(ctx, b)
		case "drop":
			for i := len(m.slots) - 1; i >= 0; i-- {
				if m.slots[i].b == b {
					if err := m.discard(i); err != nil {
						return err
					}
				}
			}
			return nil
		case "load":
			if b.Name == "comfyui" {
				return errors.New("submit a workflow to load ComfyUI")
			}
			if model == "" {
				model = b.Model
			}
			if model != b.Model && (!b.multi() || b.Peaks[model] == 0) {
				return errors.New("model not configured for manual load")
			}
			if err := m.prepare(ctx, b, model); err != nil {
				return err
			}
			if !b.resident {
				if err := b.switchModel(ctx, model, true); err != nil {
					return err
				}
				b.resident = true
			}
			return nil
		}
	}
	return errors.New("unknown action or backend")
}
func (m *manager) release(ctx context.Context, b *backend) error {
	ids, err := b.loaded(ctx)
	if err != nil {
		return err
	}
	if b.Name == "comfyui" {
		ids = []string{b.Model}
	}
	if len(ids) > 1 {
		for _, id := range ids {
			if err = b.switchModel(ctx, id, false); err != nil {
				return err
			}
		}
		return m.discover(ctx, b)
	}
	if len(ids) == 0 {
		b.resident = false
		b.state = "unloaded"
		return nil
	}
	b.model = ids[0]
	b.resident = true
	return m.evict(ctx, b)
}
func (m *manager) sweep() {
	select {
	case m.lane <- struct{}{}:
	default:
		return
	}
	defer m.leave()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for _, b := range m.backends {
		if b.Name == "comfyui" {
			check, stop := context.WithTimeout(ctx, 3*time.Second)
			busy, err := b.queue(check)
			stop()
			if err != nil {
				b.state = "unknown"
				b.err = err.Error()
				continue
			}
			if busy {
				b.state = "busy"
				b.resident = true
				b.model = b.Model
				b.last = time.Now()
				continue
			}
			b.err = ""
			if !b.resident {
				b.state = "unloaded"
				continue
			}
			b.state = "ready"
		} else if m.discover(ctx, b) != nil || !b.resident {
			continue
		}
		idle := m.policy.Idle
		if b.Name == "comfyui" {
			idle = m.policy.ComfyIdle
		}
		if idle > 0 && time.Since(b.last) >= time.Duration(idle)*time.Second {
			if err := m.evict(ctx, b); err != nil {
				b.err = err.Error()
			}
		}
	}
}

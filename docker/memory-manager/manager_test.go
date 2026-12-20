package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type managerTestSlotCall struct {
	Action string
	Model  string
	File   string
}

type managerTestPrism struct {
	srv         *httptest.Server
	mu          sync.Mutex
	loaded      string
	reqs        []string
	slots       []managerTestSlotCall
	slotDir     string
	saveSize    int
	failRestore bool
}

func (f *managerTestPrism) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}

		f.mu.Lock()
		defer f.mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			data := []map[string]any{}
			if f.loaded != "" {
				data = append(data, map[string]any{
					"id":     f.loaded,
					"status": map[string]any{"value": "loaded"},
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case r.Method == http.MethodPost && r.URL.Path == "/models/load":
			model, _ := body["model"].(string)
			f.reqs = append(f.reqs, "load:"+model)
			f.loaded = model
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && r.URL.Path == "/models/unload":
			model, _ := body["model"].(string)
			f.reqs = append(f.reqs, "unload:"+model)
			if f.loaded == model {
				f.loaded = ""
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && r.URL.Path == "/slots/0":
			action := r.URL.Query().Get("action")
			model, _ := body["model"].(string)
			file, _ := body["filename"].(string)
			f.slots = append(f.slots, managerTestSlotCall{Action: action, Model: model, File: file})
			if action == "restore" && f.failRestore {
				http.Error(w, "restore failed", http.StatusInternalServerError)
				return
			}
			if action == "save" {
				if err := os.WriteFile(filepath.Join(f.slotDir, file), make([]byte, f.saveSize), 0600); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	})
}

func managerTestNewPrism(t *testing.T, model string, peak int, peaks map[string]int) (*backend, *managerTestPrism) {
	t.Helper()
	f := &managerTestPrism{slotDir: t.TempDir(), saveSize: 1024}
	f.srv = httptest.NewServer(f.handler())
	t.Cleanup(f.srv.Close)
	b, err := newBackend(Config{Name: "prism", URL: f.srv.URL, Model: model, Peak: peak, Peaks: peaks})
	if err != nil {
		t.Fatalf("newBackend(prism): %v", err)
	}
	b.Slots = f.slotDir
	return b, f
}

func (f *managerTestPrism) setLoaded(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loaded = id
}

func (f *managerTestPrism) loadedModel() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loaded
}

func (f *managerTestPrism) setSaveSize(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saveSize = n
}

func (f *managerTestPrism) setFailRestore(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failRestore = v
}

func (f *managerTestPrism) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func (f *managerTestPrism) slotCalls() []managerTestSlotCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]managerTestSlotCall(nil), f.slots...)
}

func managerTestMemory(total, used, ramFree int) func() (Memory, error) {
	return func() (Memory, error) {
		return Memory{Total: total, Used: used, RAMFree: ramFree}, nil
	}
}

func managerTestCheckRequests(t *testing.T, f *managerTestPrism, want ...string) {
	t.Helper()
	got := f.requests()
	if len(got) != len(want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("requests = %v, want %v", got, want)
		}
	}
}

func TestManagerSwitchOrderEvictsOldestResidentFirst(t *testing.T) {
	b1, f1 := managerTestNewPrism(t, "old-model", 3000, nil)
	b2, f2 := managerTestNewPrism(t, "new-model", 3000, nil)
	b3, f3 := managerTestNewPrism(t, "incoming", 4000, nil)
	f1.setLoaded("old-model")
	f2.setLoaded("new-model")

	now := time.Now()
	b1.resident, b1.model, b1.last, b1.state = true, "old-model", now.Add(-3*time.Minute), "ready"
	b2.resident, b2.model, b2.last, b2.state = true, "new-model", now.Add(-time.Minute), "ready"

	m := newManager([]*backend{b1, b2, b3}, Policy{Idle: 0, Reserve: 1000, RAMFloor: 256})
	m.memory = func() (Memory, error) {
		used := 0
		if f1.loadedModel() != "" {
			used += 3000
		}
		if f2.loadedModel() != "" {
			used += 3000
		}
		if f3.loadedModel() != "" {
			used += 4000
		}
		return Memory{Total: 7500, Used: used, RAMFree: 4096}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.prepare(ctx, b3, "incoming"); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	managerTestCheckRequests(t, f1, "unload:old-model")
	managerTestCheckRequests(t, f2, "unload:new-model")
	managerTestCheckRequests(t, f3, "load:incoming")
	if b1.resident || b2.resident {
		t.Fatalf("expected both older residents evicted: b1=%v b2=%v", b1.resident, b2.resident)
	}
	if !b3.resident || b3.model != "incoming" || b3.state != "ready" {
		t.Fatalf("target state = resident:%v model:%q state:%q", b3.resident, b3.model, b3.state)
	}
}

func TestManagerSwitchOrderReservedPeakBudgetEvictsAll(t *testing.T) {
	b1, f1 := managerTestNewPrism(t, "m1", 3000, nil)
	b2, f2 := managerTestNewPrism(t, "m2", 3000, nil)
	b3, f3 := managerTestNewPrism(t, "m3", 3000, nil)
	f1.setLoaded("m1")
	f2.setLoaded("m2")

	now := time.Now()
	b1.resident, b1.model, b1.last, b1.state = true, "m1", now.Add(-2*time.Minute), "ready"
	b2.resident, b2.model, b2.last, b2.state = true, "m2", now.Add(-time.Minute), "ready"

	m := newManager([]*backend{b1, b2, b3}, Policy{Idle: 0, Reserve: 1000, RAMFloor: 256})
	m.memory = managerTestMemory(5000, 0, 4096)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.prepare(ctx, b3, "m3"); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	managerTestCheckRequests(t, f1, "unload:m1")
	managerTestCheckRequests(t, f2, "unload:m2")
	managerTestCheckRequests(t, f3, "load:m3")
	if b1.resident || b2.resident {
		t.Fatalf("expected all residents evicted for reserved peak budget")
	}
}

func TestManagerSwitchOrderEvictsSelfBeforeOthers(t *testing.T) {
	b1, f1 := managerTestNewPrism(t, "old-model", 3000, map[string]int{"incoming": 4000})
	b2, f2 := managerTestNewPrism(t, "other-model", 3000, nil)
	f1.setLoaded("old-model")
	f2.setLoaded("other-model")

	now := time.Now()
	b1.resident, b1.model, b1.last, b1.state = true, "old-model", now.Add(-2*time.Minute), "ready"
	b2.resident, b2.model, b2.last, b2.state = true, "other-model", now.Add(-3*time.Minute), "ready"

	m := newManager([]*backend{b1, b2}, Policy{Idle: 0, Reserve: 1000, RAMFloor: 256})
	m.memory = func() (Memory, error) {
		used := 0
		if f1.loadedModel() == "old-model" {
			used += 3000
		} else if f1.loadedModel() != "" {
			used += 4000
		}
		if f2.loadedModel() != "" {
			used += 3000
		}
		return Memory{Total: 12000, Used: used, RAMFree: 4096}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.prepare(ctx, b1, "incoming"); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	managerTestCheckRequests(t, f1, "unload:old-model", "load:incoming")
	managerTestCheckRequests(t, f2)
	if !b2.resident {
		t.Fatalf("expected newer other resident to stay loaded")
	}
}

func TestManagerPrepareRejectsInvalidVramBudgets(t *testing.T) {
	t.Run("no configured model peak", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "base", 1000, nil)
		b.Peaks = map[string]int{"zero": 0}
		m := newManager([]*backend{b}, Policy{Reserve: 128, RAMFloor: 256})
		m.memory = managerTestMemory(8192, 0, 4096)
		err := m.prepare(context.Background(), b, "zero")
		if err == nil || !strings.Contains(err.Error(), "no configured VRAM budget") {
			t.Fatalf("prepare error = %v", err)
		}
		managerTestCheckRequests(t, f)
	})

	t.Run("reserve exceeds physical total", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "m", 4000, nil)
		m := newManager([]*backend{b}, Policy{Reserve: 1500, RAMFloor: 256})
		m.memory = managerTestMemory(5000, 0, 4096)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := m.prepare(ctx, b, "m")
		if err == nil || !strings.Contains(err.Error(), "exceeds physical VRAM") {
			t.Fatalf("prepare error = %v", err)
		}
		managerTestCheckRequests(t, f)
	})

	t.Run("RAM below safety floor", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "m", 4000, nil)
		m := newManager([]*backend{b}, Policy{Reserve: 1000, RAMFloor: 256})
		m.memory = managerTestMemory(8192, 0, 100)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		err := m.prepare(ctx, b, "m")
		if err == nil || !strings.Contains(err.Error(), "RAM below safety floor") {
			t.Fatalf("prepare error = %v", err)
		}
		managerTestCheckRequests(t, f)
	})

	t.Run("waits until context deadline when free VRAM stays short", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "m", 4000, nil)
		m := newManager([]*backend{b}, Policy{Reserve: 1000, RAMFloor: 256})
		m.memory = managerTestMemory(8192, 6000, 4096)
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err := m.prepare(ctx, b, "m")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("prepare error = %v, want context deadline exceeded", err)
		}
		managerTestCheckRequests(t, f)
	})

	t.Run("same model resident needs no extra budget", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "m", 4000, nil)
		f.setLoaded("m")
		b.resident, b.model, b.state = true, "m", "ready"
		m := newManager([]*backend{b}, Policy{Reserve: 1000, RAMFloor: 256})
		m.memory = managerTestMemory(5000, 4000, 4096)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := m.prepare(ctx, b, "m"); err != nil {
			t.Fatalf("prepare: %v", err)
		}
		managerTestCheckRequests(t, f)
		if b.state != "ready" {
			t.Fatalf("state = %q, want ready", b.state)
		}
	})
}

func TestManagerIdleSweepEvictsOnlyExpiredBackends(t *testing.T) {
	bIdle, fIdle := managerTestNewPrism(t, "idle-model", 1000, nil)
	bFresh, fFresh := managerTestNewPrism(t, "fresh-model", 1000, nil)
	fIdle.setLoaded("idle-model")
	fFresh.setLoaded("fresh-model")

	now := time.Now()
	bIdle.resident, bIdle.model, bIdle.last, bIdle.state = true, "idle-model", now.Add(-11*time.Second), "ready"
	bFresh.resident, bFresh.model, bFresh.last, bFresh.state = true, "fresh-model", now.Add(-5*time.Second), "ready"

	m := newManager([]*backend{bIdle, bFresh}, Policy{Idle: 10, Reserve: 128, RAMFloor: 256})
	m.memory = managerTestMemory(8192, 2000, 4096)
	m.sweep()

	managerTestCheckRequests(t, fIdle, "unload:idle-model")
	managerTestCheckRequests(t, fFresh)
	if bIdle.resident || bIdle.state != "unloaded" {
		t.Fatalf("idle backend = resident:%v state:%q, want unloaded", bIdle.resident, bIdle.state)
	}
	if !bFresh.resident || bFresh.state != "ready" {
		t.Fatalf("fresh backend = resident:%v state:%q, want ready", bFresh.resident, bFresh.state)
	}

	t.Run("idle zero disables eviction", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "m", 1000, nil)
		f.setLoaded("m")
		b.resident, b.model, b.last, b.state = true, "m", time.Now().Add(-time.Hour), "ready"
		m := newManager([]*backend{b}, Policy{Idle: 0, Reserve: 128, RAMFloor: 256})
		m.memory = managerTestMemory(8192, 0, 4096)
		m.sweep()
		managerTestCheckRequests(t, f)
		if !b.resident || b.state != "ready" {
			t.Fatalf("backend = resident:%v state:%q, want ready", b.resident, b.state)
		}
	})
}

func TestManagerSnapshotCountAndSizeTrim(t *testing.T) {
	t.Run("count trim and policy shrink", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "default", 1000, nil)
		f.setSaveSize(1 << 20)
		p := Policy{Idle: 0, Reserve: 128, ParkModels: 2, ParkMiB: 8, RAMFloor: 256}
		m := newManager([]*backend{b}, p)
		m.memory = managerTestMemory(8192, 0, 4096)

		for _, model := range []string{"m1", "m2", "m3"} {
			b.model = model
			m.park(context.Background(), b)
		}
		calls := f.slotCalls()
		if len(calls) != 3 {
			t.Fatalf("slot calls = %d, want 3", len(calls))
		}
		if len(m.slots) != 2 || m.slots[0].model != "m2" || m.slots[1].model != "m3" {
			t.Fatalf("slots = %+v, want m2,m3", m.slots)
		}
		for _, s := range m.slots {
			if s.size != 1 {
				t.Fatalf("slot %s size = %d, want 1", s.model, s.size)
			}
			if !regexp.MustCompile(`^ainode-[0-9a-f]{32}\.slot$`).MatchString(s.file) {
				t.Fatalf("slot file = %q, want safe random name", s.file)
			}
			if _, err := os.Stat(filepath.Join(b.Slots, s.file)); err != nil {
				t.Fatalf("slot file %s missing: %v", s.file, err)
			}
		}
		if _, err := os.Stat(filepath.Join(b.Slots, calls[0].File)); !os.IsNotExist(err) {
			t.Fatalf("oldest trimmed file still present: %v", err)
		}
		if got := m.parked(nil); got != 2 {
			t.Fatalf("parked = %d, want 2", got)
		}

		p.ParkModels = 1
		if err := m.updatePolicy(p); err != nil {
			t.Fatalf("updatePolicy: %v", err)
		}
		if len(m.slots) != 1 || m.slots[0].model != "m3" {
			t.Fatalf("slots after shrink = %+v, want only m3", m.slots)
		}
		if _, err := os.Stat(filepath.Join(b.Slots, calls[1].File)); !os.IsNotExist(err) {
			t.Fatalf("m2 file still present after policy shrink: %v", err)
		}
	})

	t.Run("size trim removes oldest snapshots", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "default", 1000, nil)
		f.setSaveSize(2 << 20)
		m := newManager([]*backend{b}, Policy{Idle: 0, Reserve: 128, ParkModels: 10, ParkMiB: 5, RAMFloor: 256})
		m.memory = managerTestMemory(8192, 0, 4096)

		for _, model := range []string{"m1", "m2", "m3"} {
			b.model = model
			m.park(context.Background(), b)
		}
		calls := f.slotCalls()
		if len(calls) != 3 {
			t.Fatalf("slot calls = %d, want 3", len(calls))
		}
		if len(m.slots) != 2 || m.slots[0].model != "m2" || m.slots[1].model != "m3" {
			t.Fatalf("slots = %+v, want m2,m3", m.slots)
		}
		if m.slots[0].size != 2 || m.slots[1].size != 2 || m.parked(nil) != 4 {
			t.Fatalf("parked sizes = %+v total %d, want 2,2 total 4", m.slots, m.parked(nil))
		}
		if _, err := os.Stat(filepath.Join(b.Slots, calls[0].File)); !os.IsNotExist(err) {
			t.Fatalf("oldest oversized-total file still present: %v", err)
		}
	})
}

func TestManagerSnapshotRejectsInvalidFilesAndFloor(t *testing.T) {
	t.Run("zero-size save rejected", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "m", 1000, nil)
		f.setSaveSize(0)
		m := newManager([]*backend{b}, Policy{Idle: 0, Reserve: 128, ParkModels: 2, ParkMiB: 2, RAMFloor: 256})
		m.memory = managerTestMemory(8192, 0, 4096)
		b.model = "m"
		m.park(context.Background(), b)
		if len(m.slots) != 0 || len(f.slotCalls()) != 1 {
			t.Fatalf("slots=%d calls=%d, want 0 and 1", len(m.slots), len(f.slotCalls()))
		}
		if !strings.Contains(m.notice, "Snapshot unavailable or too large") {
			t.Fatalf("notice = %q", m.notice)
		}
		entries, err := os.ReadDir(b.Slots)
		if err != nil || len(entries) != 0 {
			t.Fatalf("slot dir entries=%d err=%v, want empty", len(entries), err)
		}
	})

	t.Run("file larger than ParkMiB rejected", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "m", 1000, nil)
		f.setSaveSize((2 << 20) + 1)
		m := newManager([]*backend{b}, Policy{Idle: 0, Reserve: 128, ParkModels: 2, ParkMiB: 2, RAMFloor: 256})
		m.memory = managerTestMemory(8192, 0, 4096)
		b.model = "m"
		m.park(context.Background(), b)
		if len(m.slots) != 0 || len(f.slotCalls()) != 1 {
			t.Fatalf("slots=%d calls=%d, want 0 and 1", len(m.slots), len(f.slotCalls()))
		}
		entries, err := os.ReadDir(b.Slots)
		if err != nil || len(entries) != 0 {
			t.Fatalf("slot dir entries=%d err=%v, want empty", len(entries), err)
		}
	})

	t.Run("RAM safety floor skips snapshot", func(t *testing.T) {
		b, f := managerTestNewPrism(t, "m", 1000, nil)
		m := newManager([]*backend{b}, Policy{Idle: 0, Reserve: 128, ParkModels: 2, ParkMiB: 2, RAMFloor: 256})
		m.memory = managerTestMemory(8192, 0, 258)
		b.model = "m"
		m.park(context.Background(), b)
		if len(m.slots) != 0 || len(f.slotCalls()) != 0 {
			t.Fatalf("slots=%d calls=%d, want 0 and 0", len(m.slots), len(f.slotCalls()))
		}
		if m.notice != "Skipped snapshot: RAM safety floor" {
			t.Fatalf("notice = %q", m.notice)
		}
	})
}

func TestManagerSnapshotReplaceSameModel(t *testing.T) {
	b, f := managerTestNewPrism(t, "m", 1000, nil)
	m := newManager([]*backend{b}, Policy{Idle: 0, Reserve: 128, ParkModels: 5, ParkMiB: 8, RAMFloor: 256})
	m.memory = managerTestMemory(8192, 0, 4096)
	b.model = "m"
	m.park(context.Background(), b)
	m.park(context.Background(), b)

	calls := f.slotCalls()
	if len(calls) != 2 {
		t.Fatalf("slot calls = %d, want 2", len(calls))
	}
	if calls[0].File == calls[1].File {
		t.Fatalf("replacement reused filename %q", calls[0].File)
	}
	if len(m.slots) != 1 || m.slots[0].file != calls[1].File {
		t.Fatalf("slots = %+v, want only latest file", m.slots)
	}
	if _, err := os.Stat(filepath.Join(b.Slots, calls[0].File)); !os.IsNotExist(err) {
		t.Fatalf("old snapshot file still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(b.Slots, calls[1].File)); err != nil {
		t.Fatalf("new snapshot file missing: %v", err)
	}
}

func TestManagerSnapshotRestore(t *testing.T) {
	b, f := managerTestNewPrism(t, "m", 1000, nil)
	m := newManager([]*backend{b}, Policy{Idle: 0, Reserve: 128, ParkModels: 5, ParkMiB: 8, RAMFloor: 256})
	m.memory = managerTestMemory(8192, 0, 4096)
	for _, model := range []string{"m1", "m2"} {
		b.model = model
		m.park(context.Background(), b)
	}
	calls := f.slotCalls()
	if len(calls) != 2 {
		t.Fatalf("save calls = %d, want 2", len(calls))
	}
	m1File, m2File := calls[0].File, calls[1].File

	b.model = "m1"
	m.restore(context.Background(), b)
	calls = f.slotCalls()
	if len(calls) != 3 || calls[2] != (managerTestSlotCall{Action: "restore", Model: "m1", File: m1File}) {
		t.Fatalf("restore calls = %+v", calls)
	}
	if m.notice != "Restored prism context" {
		t.Fatalf("notice = %q", m.notice)
	}
	if len(m.slots) != 1 || m.slots[0].model != "m2" {
		t.Fatalf("remaining slots = %+v, want m2", m.slots)
	}
	if _, err := os.Stat(filepath.Join(b.Slots, m1File)); !os.IsNotExist(err) {
		t.Fatalf("consumed restore file still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(b.Slots, m2File)); err != nil {
		t.Fatalf("unrelated snapshot missing: %v", err)
	}

	b.model = "other"
	m.restore(context.Background(), b)
	if got := len(f.slotCalls()); got != 3 {
		t.Fatalf("mismatch triggered restore call, calls = %d", got)
	}
	if len(m.slots) != 1 {
		t.Fatalf("mismatch altered slots: %+v", m.slots)
	}

	b.model = "m2"
	f.setFailRestore(true)
	m.restore(context.Background(), b)
	calls = f.slotCalls()
	if len(calls) != 4 || calls[3] != (managerTestSlotCall{Action: "restore", Model: "m2", File: m2File}) {
		t.Fatalf("failed restore calls = %+v", calls)
	}
	if m.notice != "Restore failed; replaying prompt" {
		t.Fatalf("notice = %q", m.notice)
	}
	if len(m.slots) != 0 {
		t.Fatalf("failed restore left slots: %+v", m.slots)
	}
	if _, err := os.Stat(filepath.Join(b.Slots, m2File)); !os.IsNotExist(err) {
		t.Fatalf("failed restore file still present: %v", err)
	}
}

func TestManagerPolicyValidation(t *testing.T) {
	maxPolicy := Policy{Idle: 604800, ComfyIdle: 604800, Reserve: 1 << 24, ParkModels: 128, ParkMiB: 1 << 24, RAMFloor: 1 << 24}
	cases := []struct {
		name string
		p    Policy
		want bool
	}{
		{"zero", Policy{}, true},
		{"mid", Policy{Idle: 30, ComfyIdle: 60, Reserve: 512, ParkModels: 2, ParkMiB: 64, RAMFloor: 256}, true},
		{"max", maxPolicy, true},
		{"idle negative", Policy{Idle: -1}, false},
		{"idle over max", Policy{Idle: 604801}, false},
		{"comfy idle negative", Policy{ComfyIdle: -1}, false},
		{"comfy idle over max", Policy{ComfyIdle: 604801}, false},
		{"reserve negative", Policy{Reserve: -1}, false},
		{"reserve over max", Policy{Reserve: (1 << 24) + 1}, false},
		{"park models negative", Policy{ParkModels: -1}, false},
		{"park models over max", Policy{ParkModels: 129}, false},
		{"park mib negative", Policy{ParkMiB: -1}, false},
		{"park mib over max", Policy{ParkMiB: (1 << 24) + 1}, false},
		{"ram floor negative", Policy{RAMFloor: -1}, false},
		{"ram floor over max", Policy{RAMFloor: (1 << 24) + 1}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.valid(); got != tc.want {
				t.Fatalf("valid() = %v, want %v for %+v", got, tc.want, tc.p)
			}
		})
	}
}

func TestManagerPolicyPersistence(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "policy.json")
	m := newManager(nil, Policy{Idle: 1, Reserve: 128, RAMFloor: 256})
	m.policyFile = file

	want := Policy{Idle: 604800, ComfyIdle: 604800, Reserve: 1 << 24, ParkModels: 128, ParkMiB: 1 << 24, RAMFloor: 1 << 24}
	if err := m.updatePolicy(want); err != nil {
		t.Fatalf("updatePolicy: %v", err)
	}
	if m.policy != want {
		t.Fatalf("policy = %+v, want %+v", m.policy, want)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatalf("stat policy file: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("policy file mode = %o, want 600", info.Mode().Perm())
	}
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read policy file: %v", err)
	}
	var got Policy
	if err := json.Unmarshal(before, &got); err != nil {
		t.Fatalf("unmarshal policy file: %v", err)
	}
	if got != want {
		t.Fatalf("persisted policy = %+v, want %+v", got, want)
	}
	if _, err := os.Stat(file + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp policy file left behind: %v", err)
	}

	bad := want
	bad.ParkModels = 129
	if err := m.updatePolicy(bad); err == nil || !strings.Contains(err.Error(), "policy out of range") {
		t.Fatalf("updatePolicy(bad) error = %v", err)
	}
	if m.policy != want {
		t.Fatalf("invalid update changed in-memory policy to %+v", m.policy)
	}
	after, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read policy file after invalid update: %v", err)
	}
	if string(after) != string(before) {
		t.Fatalf("invalid update changed policy file: %s", after)
	}
}

func TestManagerSetupPolicyPersistenceReload(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("k", 40)
	writeFile := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	writeFile("manager.key", []byte(key+"\n"))

	configPolicy := Policy{Idle: 5, ComfyIdle: 6, Reserve: 64, ParkModels: 1, ParkMiB: 4, RAMFloor: 128}
	cfg := struct {
		Policy   Policy   `json:"policy"`
		Backends []Config `json:"backends"`
	}{
		Policy:   configPolicy,
		Backends: []Config{{Name: "prism", URL: "http://127.0.0.1:1", Model: "m", Peak: 1024}},
	}
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	writeFile("config.json", rawCfg)

	persisted := Policy{Idle: 42, ComfyIdle: 7, Reserve: 200, ParkModels: 3, ParkMiB: 50, RAMFloor: 512}
	rawPolicy, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		t.Fatalf("marshal policy: %v", err)
	}
	writeFile("policy.json", rawPolicy)

	m, gotKey, err := setup(dir)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	if gotKey != key {
		t.Fatalf("setup key = %q, want %q", gotKey, key)
	}
	if m.policy != persisted {
		t.Fatalf("loaded policy = %+v, want persisted %+v", m.policy, persisted)
	}
	if m.policyFile != filepath.Join(dir, "policy.json") {
		t.Fatalf("policyFile = %q", m.policyFile)
	}

	updated := Policy{Idle: 43, ComfyIdle: 8, Reserve: 256, ParkModels: 4, ParkMiB: 64, RAMFloor: 768}
	if err := m.updatePolicy(updated); err != nil {
		t.Fatalf("updatePolicy: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "policy.json"))
	if err != nil {
		t.Fatalf("stat persisted policy: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("persisted policy mode = %o, want 600", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, "policy.json.tmp")); !os.IsNotExist(err) {
		t.Fatalf("temp policy file left behind: %v", err)
	}

	reloaded, _, err := setup(dir)
	if err != nil {
		t.Fatalf("setup reload: %v", err)
	}
	if reloaded.policy != updated {
		t.Fatalf("reloaded policy = %+v, want %+v", reloaded.policy, updated)
	}
}

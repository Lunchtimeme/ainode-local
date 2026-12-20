package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// A backend can host many names, but only one GPU model is admitted per
// engine at a time. Peak is the entire footprint, not just weight size.
type requestDefaults struct {
	System string   `json:"system,omitempty"`
	Stop   []string `json:"stop,omitempty"`
}
type Config struct {
	Defaults map[string]requestDefaults `json:"defaults,omitempty"`
	Name     string                     `json:"name"`
	URL      string                     `json:"url"`
	Model    string                     `json:"model"`
	Peak     int                        `json:"peak_mib"`
	Peaks    map[string]int             `json:"models"`
	Slots    string                     `json:"slots"`
}
type backend struct {
	Config
	token        string
	model        string
	resident     bool
	slotLimitMiB int
	workflowMiB  int // observed retained allocation, never credit the full workflow peak blindly
	last         time.Time
	state        string
	err          string
}

func (b *backend) peak(model string) int {
	if n, ok := b.Peaks[model]; ok {
		return n
	}
	if b.Name == "ollama" {
		base := strings.TrimSuffix(model, ":latest")
		if n := b.Peaks[base]; n > 0 {
			return n
		}
		if n := b.Peaks[base+":latest"]; n > 0 {
			return n
		}
	}
	return b.Peak
}
func (b *backend) multi() bool { return b.Name != "strata" && b.Name != "comfyui" }
func (b *backend) current() string {
	if b.model != "" {
		return b.model
	}
	return b.Model
}

var errTransition = errors.New("router model is changing state")

var controlClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (b *backend) call(ctx context.Context, path string, in, out any) error {
	method := "GET"
	var body io.Reader
	if in != nil {
		method = "POST"
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.URL+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	client := *controlClient
	if ports[b.Name] == 0 {
		client.Transport = routerTransport
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s control endpoint unavailable", b.Name)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: HTTP %d", b.Name, path, resp.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
	}
	_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	return err
}
func (b *backend) queue(ctx context.Context) (bool, error) {
	var q struct {
		Running []json.RawMessage `json:"queue_running"`
		Pending []json.RawMessage `json:"queue_pending"`
	}
	if err := b.call(ctx, "/queue", nil, &q); err != nil {
		return false, err
	}
	if q.Running == nil || q.Pending == nil {
		return false, errors.New("invalid ComfyUI queue response")
	}
	return len(q.Running)+len(q.Pending) > 0, nil
}

// Discovery never calls a generation endpoint. A browser tab, WebSocket or
// health check must not wake a model or count as a GPU job.
func (b *backend) loaded(ctx context.Context) ([]string, error) {
	for {
		ids, err := b.probe(ctx)
		if !errors.Is(err, errTransition) {
			return ids, err
		}
		if err = wait(ctx, 250*time.Millisecond); err != nil {
			return nil, err
		}
	}
}
func (b *backend) probe(ctx context.Context) ([]string, error) {
	var ids []string
	switch b.engine() {
	case "ollama":
		var x struct {
			Models []struct{ Name, Model string }
		}
		if err := b.call(ctx, "/api/ps", nil, &x); err != nil {
			return nil, err
		}
		for _, m := range x.Models {
			id := m.Name
			if id == "" {
				id = m.Model
			}
			if id != "" {
				ids = append(ids, id)
			}
		}
	case "prism", "llm":
		var x struct {
			Data []struct {
				ID     string
				Status struct{ Value string }
			}
		}
		if err := b.call(ctx, "/v1/models", nil, &x); err != nil {
			return nil, err
		}
		for _, m := range x.Data {
			switch m.Status.Value {
			case "loaded":
				ids = append(ids, m.ID)
			case "loading", "unloading":
				return nil, errTransition
			case "sleeping", "unloaded", "failed":
			default:
				return nil, errors.New("router not ready or missing status.value")
			}
		}
	case "strata":
		var x struct{ Loaded *bool }
		if err := b.call(ctx, "/v1/status", nil, &x); err != nil {
			return nil, err
		}
		if x.Loaded == nil {
			return nil, errors.New("missing Strata loaded status")
		}
		if *x.Loaded {
			ids = append(ids, b.Model)
		}
	case "comfyui":
		busy, err := b.queue(ctx)
		if err != nil {
			return nil, err
		}
		if busy || b.resident {
			ids = append(ids, b.Model)
		}
	}
	return ids, nil
}
func (b *backend) switchModel(ctx context.Context, id string, load bool) error {
	action := "unload"
	if load {
		action = "load"
	}
	obj := map[string]any{"model": id}
	switch b.engine() {
	case "ollama":
		obj["stream"] = false
		obj["keep_alive"] = 0
		if load {
			obj["keep_alive"] = -1
		}
		return b.call(ctx, "/api/generate", obj, nil)
	case "strata":
		return b.call(ctx, "/v1/"+action, map[string]any{}, nil)
	case "prism", "llm":
		return b.call(ctx, "/models/"+action, obj, nil)
	case "comfyui":
		if load {
			return errors.New("ComfyUI loads through workflow submission")
		}
		busy, err := b.queue(ctx)
		if err != nil {
			return err
		}
		if busy {
			return errors.New("ComfyUI queue is active")
		}
		return b.call(ctx, "/free", map[string]bool{"unload_models": true, "free_memory": true}, nil)
	}
	return errors.New("unsupported backend")
}
func (b *backend) slot(ctx context.Context, id, file, action string) error {
	path := "/slots/0?action=" + action
	body := map[string]string{"filename": file}
	if b.Name != "strata" {
		path += "&model=" + url.QueryEscape(id)
		body["model"] = id
	}
	return b.call(ctx, path, body, nil)
}
func newBackend(c Config) (*backend, error) {
	u, e := url.Parse(c.URL)
	if e != nil || u.Host == "" || u.User != nil || u.Scheme != "http" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("expected an internal http://host:port origin")
	}
	if c.Name == "llm" && strings.HasSuffix(c.Model, ":latest") {
		return nil, errors.New("omit the implicit :latest suffix")
	}
	if ports[c.Name] == 0 || c.Peak < 0 || c.Peak > 1<<24 || c.Model == "" {
		return nil, errors.New("invalid backend name, model or peak")
	}
	for id, n := range c.Peaks {
		if id == "" || (c.Name == "llm" && strings.HasSuffix(id, ":latest")) || n <= 0 || n > 1<<24 {
			return nil, errors.New("invalid model peak")
		}
	}
	b := &backend{Config: c, state: "unknown"}
	if b.peak(c.Model) <= 0 {
		return nil, errors.New("missing default model peak")
	}
	if c.Name == "strata" {
		b.token = os.Getenv("STRATA_API_KEY")
	}
	if c.Slots != "" {
		if c.Name == "ollama" || c.Name == "comfyui" {
			return nil, errors.New("no snapshot API")
		}
		if b.slotLimitMiB, e = checkSlots(c.Slots); e != nil {
			return nil, e
		}
	}
	return b, nil
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"time"
)

// Keep native paths and dedicated ports, including ComfyUI's absolute URLs.
var ports = map[string]int{"ollama": 11434, "prism": 8080, "comfyui": 8188, "strata": 18080, "llm": 19873}

func problem(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}
func classify(b *backend, r *http.Request) (job, allowed bool) {
	p := strings.TrimSuffix(r.URL.Path, "/")
	if p == "" {
		p = "/"
	}
	if path.Clean(p) != p || strings.ContainsAny(p, "\\\x00") {
		return false, false
	}
	if b.Name == "comfyui" {
		if p == "/free" || p == "/api/free" {
			return false, false
		}
		return r.Method == "POST" && (p == "/prompt" || p == "/api/prompt"), true
	}
	if r.Method == "GET" || r.Method == "HEAD" || r.Method == "OPTIONS" {
		// Router metadata only; per-model endpoints can trigger autoload on GET.
		switch p {
		case "/", "/health", "/v1/health", "/models", "/v1/models", "/api/tags", "/api/ps", "/api/version", "/v1/status", "/status":
			return false, true
		}
		return false, strings.HasPrefix(p, "/v1/models/")
	}
	if r.Method != "POST" {
		return false, false
	}
	switch p {
	case "/api/show":
		return false, b.Name == "ollama"
	case "/api/chat", "/api/generate", "/api/embed", "/api/embeddings":
		return b.Name == "ollama", b.Name == "ollama"
	case "/completion", "/completions", "/v1/completions", "/chat/completions", "/v1/chat/completions", "/responses", "/v1/responses", "/v1/messages", "/v1/messages/count_tokens", "/v1/embeddings", "/embeddings", "/embedding", "/rerank", "/v1/rerank", "/tokenize", "/detokenize", "/apply-template", "/infill":
		return true, true
	}
	return false, false
}
func modelRequest(b *backend, r *http.Request) (string, error) {
	if b.Name == "comfyui" {
		return b.Model, nil
	}
	if r.Header.Get("Content-Encoding") != "" {
		return "", errors.New("compressed inference bodies unsupported")
	}
	const limit = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	r.Body.Close()
	if err != nil || len(raw) > limit {
		return "", errors.New("inference body unreadable or larger than 64 MiB")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return "", errors.New("expected a JSON object")
	}
	var id string
	if v, ok := fields["model"]; ok && json.Unmarshal(v, &id) != nil {
		return "", errors.New("model must be a string")
	}
	useDefault := id == ""
	if useDefault {
		id = b.Model
	}
	if q := r.URL.Query()["model"]; len(q) > 1 || len(q) == 1 && q[0] != id {
		return "", errors.New("conflicting model selectors")
	}
	if b.Name == "strata" && id != b.Model {
		return "", errors.New("model does not match configured Strata backend")
	}
	if len(id) > 512 || strings.ContainsAny(id, "\r\n\x00") {
		return "", errors.New("invalid model name")
	}
	if b.Name == "ollama" && strings.HasPrefix(r.URL.Path, "/api/") {
		fields["keep_alive"] = json.RawMessage("-1")
	}
	if b.Name == "llm" {
		id = strings.TrimSuffix(id, ":latest")
		opts := b.Defaults[id]
		if len(opts.Stop) > 0 && fields["stop"] == nil {
			fields["stop"], _ = json.Marshal(opts.Stop)
		}
		if opts.System != "" && fields["messages"] != nil && (r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/chat/completions") {
			var msgs []json.RawMessage
			var first struct{ Role string }
			if json.Unmarshal(fields["messages"], &msgs) == nil && len(msgs) > 0 && json.Unmarshal(msgs[0], &first) == nil && first.Role != "system" && first.Role != "developer" {
				sys, _ := json.Marshal(map[string]string{"role": "system", "content": opts.System})
				fields["messages"], _ = json.Marshal(append([]json.RawMessage{sys}, msgs...))
			}
		}
	}
	if useDefault || b.Name == "ollama" || b.Name == "llm" {
		fields["model"], _ = json.Marshal(id)
		raw, err = json.Marshal(fields)
		if err != nil {
			return "", err
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	r.TransferEncoding = nil
	r.GetBody = nil
	return id, nil
}

const inferenceLimit = 2 * time.Hour

func (m *manager) gateway(b *backend) http.Handler {
	target, _ := url.Parse(b.URL)
	proxy := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.SetXForwarded()
		if b.Name == "comfyui" {
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Del("Authorization")
		}
	}, FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, e error) {
			problem(w, 502, errors.New("backend unavailable"))
		}}
	if ports[b.Name] == 0 {
		proxy.Transport = routerTransport
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b.Name == "llm" && r.URL.Query().Has("reload") {
			problem(w, 403, errors.New("registry reload requires dashboard enrollment"))
			return
		}
		job, ok := classify(b, r)
		if !ok {
			problem(w, 403, errors.New("not a managed route; lifecycle operations require the dashboard"))
			return
		}
		if !job {
			proxy.ServeHTTP(w, r)
			return
		}
		if b.Name == "strata" && b.token != "" && !authorized(r, b.token) {
			problem(w, 401, errors.New("invalid backend authorization"))
			return
		}
		id, err := modelRequest(b, r)
		if err != nil {
			problem(w, 400, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
		defer cancel()
		if err = m.enter(ctx); err != nil {
			problem(w, 503, err)
			return
		}
		if err = m.prepare(ctx, b, id); err != nil {
			m.notice = err.Error()
			m.leave()
			problem(w, 503, err)
			return
		}
		before := -1
		if b.Name == "comfyui" {
			if mem, e := m.memory(); e == nil {
				before = mem.Used
			}
		}
		b.resident = true
		b.state = "busy"
		m.publish()
		defer func() {
			if b.Name == "comfyui" {
				// POST /prompt returns a job ID long before inference ends. Return that
				// response immediately, keeping the GPU lane until the queue drains.
				go m.drain(b, before)
			} else {
				b.state = "ready"
				b.last = time.Now()
				m.leave()
			}
		}()
		// Admission and generation have separate budgets. Bound both a stalled
		// upstream and a downstream client that stops reading a stream.
		jobCtx, stop := context.WithTimeout(r.Context(), inferenceLimit)
		defer stop()
		deadline, _ := jobCtx.Deadline()
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(deadline)
		_ = controller.SetWriteDeadline(deadline)
		proxy.ServeHTTP(w, r.WithContext(jobCtx))
	})
}
func (m *manager) drain(b *backend, before int) {
	defer m.leave()
	defer func() { b.last = time.Now() }()
	watch, stop := context.WithTimeout(context.Background(), inferenceLimit)
	defer stop()
	for {
		ctx, cancel := context.WithTimeout(watch, 5*time.Second)
		busy, err := b.queue(ctx)
		cancel()
		if err != nil {
			b.state = "unknown"
			b.err = err.Error()
			return
		}
		if !busy {
			if mem, e := m.memory(); e == nil && before >= 0 {
				b.workflowMiB = min(b.peak(b.Model), max(0, b.workflowMiB+mem.Used-before))
			} else {
				b.workflowMiB = 0
			}
			b.state = "ready"
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func proxyTestPolicy() Policy {
	return Policy{Idle: 0, ComfyIdle: 0, Reserve: 128, ParkModels: 0, ParkMiB: 0, RAMFloor: 256}
}

func proxyTestMemoryOK() (Memory, error) {
	return Memory{Total: 8192, Used: 0, RAMFree: 4096}, nil
}

func proxyTestNewManager(t *testing.T, bs ...*backend) *manager {
	t.Helper()
	m := newManager(bs, proxyTestPolicy())
	m.memory = proxyTestMemoryOK
	return m
}

func proxyTestNewBackend(t *testing.T, name, model string, peak int, h http.Handler) (*backend, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	b, err := newBackend(Config{Name: name, URL: srv.URL, Model: model, Peak: peak})
	if err != nil {
		t.Fatalf("newBackend(%s): %v", name, err)
	}
	return b, srv
}

func proxyTestDoGateway(m *manager, b *backend, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, r)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	m.gateway(b).ServeHTTP(rec, req)
	return rec
}

func proxyTestErrorBody(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("response is not error JSON: err=%v body=%q", err, rec.Body.String())
	}
	return payload["error"]
}

func proxyTestWait(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func proxyTestPublished(m *manager, name string) (state string, active bool, errText string, found bool) {
	v := m.published.Load()
	if v == nil {
		return "", false, "", false
	}
	data, ok := v.(map[string]any)
	if !ok {
		return "", false, "", false
	}
	rows, ok := data["backends"].([]map[string]any)
	if !ok {
		return "", false, "", false
	}
	for _, row := range rows {
		if row["name"] != name {
			continue
		}
		state, _ = row["state"].(string)
		active, _ = row["active"].(bool)
		errText, _ = row["error"].(string)
		return state, active, errText, true
	}
	return "", false, "", false
}

func proxyTestPublishedNotice(m *manager) string {
	v := m.published.Load()
	if v == nil {
		return ""
	}
	data, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	notice, _ := data["notice"].(string)
	return notice
}

func proxyTestWaitLaneFree(t *testing.T, m *manager, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := m.enter(ctx); err != nil {
		t.Fatalf("GPU lane was not released: %v", err)
	}
	m.leave()
}

func proxyTestWaitState(t *testing.T, m *manager, name, want string, timeout time.Duration) {
	t.Helper()
	proxyTestWait(t, timeout, name+" state "+want, func() bool {
		state, _, _, ok := proxyTestPublished(m, name)
		return ok && state == want
	})
}

func proxyTestCountingHandler(hits *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
	})
}

type proxyTestHTTPResult struct {
	status int
	body   string
	err    error
}

func proxyTestDoHTTP(client *http.Client, method, target, body string, headers map[string]string) proxyTestHTTPResult {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, target, r)
	if err != nil {
		return proxyTestHTTPResult{err: err}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return proxyTestHTTPResult{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return proxyTestHTTPResult{status: resp.StatusCode, err: err}
	}
	return proxyTestHTTPResult{status: resp.StatusCode, body: string(raw)}
}

type proxyTestComfyFixture struct {
	mu               sync.Mutex
	busy             bool
	postPromptQueue  string
	queueCalls       int
	busyObservations int
	promptCalls      int
	promptBody       string
	promptAuth       string
	promptHost       string
}

func proxyTestNewComfyFixture() *proxyTestComfyFixture {
	return &proxyTestComfyFixture{}
}

func (f *proxyTestComfyFixture) proxyTestSetBusy(v bool) {
	f.mu.Lock()
	f.busy = v
	f.mu.Unlock()
}

func (f *proxyTestComfyFixture) proxyTestSetPostPromptQueue(mode string) {
	f.mu.Lock()
	f.postPromptQueue = mode
	f.mu.Unlock()
}

func (f *proxyTestComfyFixture) proxyTestBusyObservations() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.busyObservations
}

func (f *proxyTestComfyFixture) proxyTestQueueCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queueCalls
}

func (f *proxyTestComfyFixture) proxyTestPromptSnapshot() (body, auth, host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.promptBody, f.promptAuth, f.promptHost
}

func (f *proxyTestComfyFixture) proxyTestHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/queue":
			f.mu.Lock()
			f.queueCalls++
			busy := f.busy
			if busy {
				f.busyObservations++
			}
			afterPrompt := f.promptCalls > 0
			mode := f.postPromptQueue
			f.mu.Unlock()
			if afterPrompt {
				switch mode {
				case "error":
					http.Error(w, "queue exploded", http.StatusInternalServerError)
					return
				case "invalid":
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"queue_running":null,"queue_pending":[]}`)
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if busy {
				io.WriteString(w, `{"queue_running":[["job-1",0]],"queue_pending":[]}`)
			} else {
				io.WriteString(w, `{"queue_running":[],"queue_pending":[]}`)
			}
		case r.Method == "POST" && (r.URL.Path == "/prompt" || r.URL.Path == "/api/prompt"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.promptCalls++
			f.promptBody = string(body)
			f.promptAuth = r.Header.Get("Authorization")
			f.promptHost = r.Host
			f.busy = true
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"prompt_id":"p-123","number":1,"node_errors":{}}`)
		default:
			http.NotFound(w, r)
		}
	})
}

func TestProxyStreamingHoldsLaneThroughLastByte(t *testing.T) {
	firstChunk := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	doRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer doRelease()

	var mu sync.Mutex
	var chatBody, generateBody string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"models":[{"name":"stream-model"}]}`)
		case "/api/chat":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			chatBody = string(raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, "{\"message\":{\"content\":\"first\"},\"done\":false}\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			close(firstChunk)
			<-release
			io.WriteString(w, "{\"message\":{\"content\":\"last\"},\"done\":true}\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		case "/api/generate":
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			generateBody = string(raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"response":"second","done":true}`)
		default:
			http.NotFound(w, r)
		}
	})
	b, _ := proxyTestNewBackend(t, "ollama", "stream-model", 1024, handler)
	m := proxyTestNewManager(t, b)
	gw := httptest.NewServer(m.gateway(b))
	t.Cleanup(gw.Close)

	type firstLineResult struct {
		status int
		line   string
		err    error
	}
	type restResult struct {
		status int
		body   string
		err    error
	}
	firstLineCh := make(chan firstLineResult, 1)
	restCh := make(chan restResult, 1)
	go func() {
		req, err := http.NewRequest("POST", gw.URL+"/api/chat",
			strings.NewReader(`{"model":"stream-model","messages":[{"role":"user","content":"hi"}],"stream":true}`))
		if err != nil {
			firstLineCh <- firstLineResult{err: err}
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := gw.Client().Do(req)
		if err != nil {
			firstLineCh <- firstLineResult{err: err}
			return
		}
		defer resp.Body.Close()
		br := bufio.NewReader(resp.Body)
		line, err := br.ReadString('\n')
		if err != nil {
			firstLineCh <- firstLineResult{status: resp.StatusCode, err: err}
			return
		}
		firstLineCh <- firstLineResult{status: resp.StatusCode, line: line}
		rest, err := io.ReadAll(br)
		restCh <- restResult{status: resp.StatusCode, body: string(rest), err: err}
	}()

	var first firstLineResult
	select {
	case first = <-firstLineCh:
	case <-time.After(3 * time.Second):
		t.Fatal("first streamed chunk was not flushed while backend was still running")
	}
	if first.err != nil {
		t.Fatalf("first streamed chunk error: %v", first.err)
	}
	if first.status != http.StatusOK || !strings.Contains(first.line, `"first"`) {
		t.Fatalf("first streamed response = status %d line %q", first.status, first.line)
	}
	proxyTestWait(t, time.Second, "ollama busy state while streaming", func() bool {
		state, active, _, ok := proxyTestPublished(m, "ollama")
		return ok && state == "busy" && active
	})

	mu.Lock()
	capturedChat := chatBody
	mu.Unlock()
	var chatFields map[string]any
	if err := json.Unmarshal([]byte(capturedChat), &chatFields); err != nil {
		t.Fatalf("backend chat body %q is invalid JSON: %v", capturedChat, err)
	}
	if chatFields["model"] != "stream-model" {
		t.Fatalf("backend chat model = %v, want stream-model", chatFields["model"])
	}
	if chatFields["keep_alive"] != float64(-1) {
		t.Fatalf("backend chat keep_alive = %v, want -1", chatFields["keep_alive"])
	}
	if _, ok := chatFields["messages"]; !ok {
		t.Fatalf("backend chat body lost messages: %v", chatFields)
	}

	secondCh := make(chan proxyTestHTTPResult, 1)
	go func() {
		secondCh <- proxyTestDoHTTP(&http.Client{Timeout: 5 * time.Second}, "POST",
			gw.URL+"/api/generate", `{"model":"stream-model","prompt":"hi"}`,
			map[string]string{"Content-Type": "application/json"})
	}()
	proxyTestWait(t, 2*time.Second, "second inference queued on lane", func() bool {
		return m.waiting.Load() == 1
	})
	select {
	case res := <-secondCh:
		t.Fatalf("second inference completed while first stream was still open: %+v", res)
	case <-time.After(120 * time.Millisecond):
	}

	doRelease()
	select {
	case rest := <-restCh:
		if rest.err != nil {
			t.Fatalf("reading stream tail: %v", rest.err)
		}
		if rest.status != http.StatusOK || !strings.Contains(rest.body, `"last"`) {
			t.Fatalf("stream tail = status %d body %q", rest.status, rest.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not finish after backend release")
	}
	select {
	case res := <-secondCh:
		if res.err != nil {
			t.Fatalf("second inference error: %v", res.err)
		}
		if res.status != http.StatusOK || !strings.Contains(res.body, `"second"`) {
			t.Fatalf("second inference = status %d body %q", res.status, res.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued inference did not run after first stream finished")
	}

	mu.Lock()
	capturedGenerate := generateBody
	mu.Unlock()
	var generateFields map[string]any
	if err := json.Unmarshal([]byte(capturedGenerate), &generateFields); err != nil {
		t.Fatalf("backend generate body %q is invalid JSON: %v", capturedGenerate, err)
	}
	if generateFields["keep_alive"] != float64(-1) || generateFields["prompt"] != "hi" {
		t.Fatalf("backend generate body = %v", generateFields)
	}
	proxyTestWaitState(t, m, "ollama", "ready", 2*time.Second)
	proxyTestWaitLaneFree(t, m, 2*time.Second)
	if m.waiting.Load() != 0 {
		t.Fatalf("waiting = %d after all requests finished", m.waiting.Load())
	}
}

func TestProxyCanceledWhileQueuedDoesNotLeakLane(t *testing.T) {
	var chatHits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"models":[{"name":"cancel-model"}]}`)
		case "/api/chat":
			chatHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"message":{"content":"ok"},"done":true}`)
		default:
			http.NotFound(w, r)
		}
	})
	b, _ := proxyTestNewBackend(t, "ollama", "cancel-model", 1024, handler)
	m := proxyTestNewManager(t, b)

	if err := m.enter(context.Background()); err != nil {
		t.Fatalf("pre-acquiring lane: %v", err)
	}
	laneHeld := true
	defer func() {
		if laneHeld {
			m.leave()
		}
	}()

	reqB := httptest.NewRequest("POST", "/api/chat",
		strings.NewReader(`{"model":"cancel-model","messages":[]}`))
	ctxB, cancelB := context.WithCancel(reqB.Context())
	defer cancelB()
	reqB = reqB.WithContext(ctxB)
	recB := httptest.NewRecorder()
	doneB := make(chan struct{})
	go func() {
		m.gateway(b).ServeHTTP(recB, reqB)
		close(doneB)
	}()
	proxyTestWait(t, 2*time.Second, "cancelable request queued", func() bool {
		return m.waiting.Load() == 1
	})
	select {
	case <-doneB:
		t.Fatal("queued request returned before its context was canceled")
	case <-time.After(80 * time.Millisecond):
	}
	cancelB()
	select {
	case <-doneB:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled queued request did not return")
	}
	if recB.Code != http.StatusServiceUnavailable {
		t.Fatalf("canceled queued status = %d, want 503", recB.Code)
	}
	if msg := proxyTestErrorBody(t, recB); !strings.Contains(msg, "context canceled") {
		t.Fatalf("canceled queued error = %q, want context canceled", msg)
	}
	if m.waiting.Load() != 0 {
		t.Fatalf("waiting = %d after cancellation", m.waiting.Load())
	}
	if len(m.lane) != 1 {
		t.Fatalf("lane occupancy = %d after cancellation, want 1 (held by test)", len(m.lane))
	}
	if chatHits.Load() != 0 {
		t.Fatalf("canceled request reached backend %d times", chatHits.Load())
	}

	recC := httptest.NewRecorder()
	reqC := httptest.NewRequest("POST", "/api/chat",
		strings.NewReader(`{"model":"cancel-model","messages":[]}`))
	doneC := make(chan struct{})
	go func() {
		m.gateway(b).ServeHTTP(recC, reqC)
		close(doneC)
	}()
	proxyTestWait(t, 2*time.Second, "replacement request queued", func() bool {
		return m.waiting.Load() == 1
	})
	select {
	case <-doneC:
		t.Fatal("replacement request ran while lane was held")
	case <-time.After(80 * time.Millisecond):
	}
	m.leave()
	laneHeld = false
	select {
	case <-doneC:
	case <-time.After(2 * time.Second):
		t.Fatal("replacement request did not run after lane release")
	}
	if recC.Code != http.StatusOK {
		t.Fatalf("replacement request status = %d, want 200 body=%q", recC.Code, recC.Body.String())
	}
	if chatHits.Load() != 1 {
		t.Fatalf("backend chat hits = %d, want 1", chatHits.Load())
	}
	if m.waiting.Load() != 0 || len(m.lane) != 0 {
		t.Fatalf("waiting=%d lane=%d after replacement request", m.waiting.Load(), len(m.lane))
	}
	proxyTestWaitState(t, m, "ollama", "ready", time.Second)

	ctxPre, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	reqPre := httptest.NewRequest("POST", "/api/chat",
		strings.NewReader(`{"model":"cancel-model","messages":[]}`)).WithContext(ctxPre)
	recPre := httptest.NewRecorder()
	m.gateway(b).ServeHTTP(recPre, reqPre)
	if recPre.Code != http.StatusServiceUnavailable {
		t.Fatalf("pre-canceled request status = %d, want 503", recPre.Code)
	}
	if msg := proxyTestErrorBody(t, recPre); !strings.Contains(msg, "context canceled") {
		t.Fatalf("pre-canceled error = %q, want context canceled", msg)
	}
	if m.waiting.Load() != 0 || len(m.lane) != 0 || chatHits.Load() != 1 {
		t.Fatalf("pre-canceled left waiting=%d lane=%d hits=%d", m.waiting.Load(), len(m.lane), chatHits.Load())
	}
}

func TestProxyComfyUIDrainHoldsLaneUntilQueueIdle(t *testing.T) {
	fx := proxyTestNewComfyFixture()
	cb, _ := proxyTestNewBackend(t, "comfyui", "comfy-model", 2048, fx.proxyTestHandler())

	var ollamaChats atomic.Int32
	ollamaHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"models":[{"name":"lane-model"}]}`)
		case "/api/chat":
			ollamaChats.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"message":{"content":"ok"},"done":true}`)
		default:
			http.NotFound(w, r)
		}
	})
	ob, _ := proxyTestNewBackend(t, "ollama", "lane-model", 1024, ollamaHandler)
	m := proxyTestNewManager(t, cb, ob)
	comfyGW := httptest.NewServer(m.gateway(cb))
	t.Cleanup(comfyGW.Close)
	ollamaGW := httptest.NewServer(m.gateway(ob))
	t.Cleanup(ollamaGW.Close)

	postBody := `{"prompt":{"1":{"class_type":"TestNode","inputs":{}}},"client_id":"agent"}`
	start := time.Now()
	res := proxyTestDoHTTP(&http.Client{Timeout: 3 * time.Second}, "POST", comfyGW.URL+"/prompt",
		postBody, map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer client-secret",
		})
	if res.err != nil {
		t.Fatalf("ComfyUI prompt request error: %v", res.err)
	}
	if res.status != http.StatusOK || !strings.Contains(res.body, "p-123") {
		t.Fatalf("ComfyUI prompt = status %d body %q", res.status, res.body)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("ComfyUI prompt response took %v; should return before queue drains", elapsed)
	}
	body, auth, host := fx.proxyTestPromptSnapshot()
	if body != postBody {
		t.Fatalf("ComfyUI prompt body = %q, want %q", body, postBody)
	}
	if auth != "" {
		t.Fatalf("ComfyUI prompt forwarded Authorization = %q, want stripped", auth)
	}
	if wantHost := strings.TrimPrefix(comfyGW.URL, "http://"); host != wantHost {
		t.Fatalf("ComfyUI prompt backend Host = %q, want %q", host, wantHost)
	}

	proxyTestWait(t, 2*time.Second, "drain polling busy ComfyUI queue", func() bool {
		return fx.proxyTestBusyObservations() >= 1
	})
	state, active, errText, ok := proxyTestPublished(m, "comfyui")
	if !ok || state != "busy" || !active || errText != "" {
		t.Fatalf("comfyui published state = %q active=%v err=%q found=%v", state, active, errText, ok)
	}

	ollamaCh := make(chan proxyTestHTTPResult, 1)
	go func() {
		ollamaCh <- proxyTestDoHTTP(&http.Client{Timeout: 5 * time.Second}, "POST",
			ollamaGW.URL+"/api/chat", `{"model":"lane-model","messages":[]}`,
			map[string]string{"Content-Type": "application/json"})
	}()
	proxyTestWait(t, 2*time.Second, "ollama inference queued behind ComfyUI drain", func() bool {
		return m.waiting.Load() == 1
	})
	select {
	case r := <-ollamaCh:
		t.Fatalf("ollama inference completed while ComfyUI queue was busy: %+v", r)
	case <-time.After(120 * time.Millisecond):
	}
	if state, active, _, ok := proxyTestPublished(m, "comfyui"); !ok || state != "busy" || !active {
		t.Fatalf("comfyui state during drain = %q active=%v found=%v", state, active, ok)
	}

	fx.proxyTestSetBusy(false)
	select {
	case r := <-ollamaCh:
		if r.err != nil {
			t.Fatalf("ollama inference error after drain: %v", r.err)
		}
		if r.status != http.StatusOK {
			t.Fatalf("ollama inference status after drain = %d body=%q", r.status, r.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ollama inference did not run after ComfyUI queue drained")
	}
	if ollamaChats.Load() != 1 {
		t.Fatalf("ollama backend chats = %d, want 1", ollamaChats.Load())
	}
	proxyTestWaitState(t, m, "comfyui", "ready", 3*time.Second)
	if state, active, errText, ok := proxyTestPublished(m, "comfyui"); !ok || state != "ready" || active || errText != "" {
		t.Fatalf("comfyui final published state = %q active=%v err=%q found=%v", state, active, errText, ok)
	}
	proxyTestWaitLaneFree(t, m, 2*time.Second)
	if fx.proxyTestQueueCalls() < 2 {
		t.Fatalf("ComfyUI queue calls = %d, want at least 2", fx.proxyTestQueueCalls())
	}
	if m.waiting.Load() != 0 {
		t.Fatalf("waiting = %d after drain completed", m.waiting.Load())
	}
}

func TestProxyComfyUIDrainErrorsReleaseLane(t *testing.T) {
	cases := []struct {
		name string
		mode string
		want string
	}{
		{name: "http error", mode: "error", want: "comfyui /queue: HTTP 500"},
		{name: "invalid queue response", mode: "invalid", want: "invalid ComfyUI queue response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := proxyTestNewComfyFixture()
			fx.proxyTestSetPostPromptQueue(tc.mode)
			b, _ := proxyTestNewBackend(t, "comfyui", "comfy-model", 2048, fx.proxyTestHandler())
			m := proxyTestNewManager(t, b)
			gw := httptest.NewServer(m.gateway(b))
			t.Cleanup(gw.Close)

			res := proxyTestDoHTTP(&http.Client{Timeout: 3 * time.Second}, "POST", gw.URL+"/prompt",
				`{"prompt":{}}`, map[string]string{"Content-Type": "application/json"})
			if res.err != nil {
				t.Fatalf("prompt request error: %v", res.err)
			}
			if res.status != http.StatusOK {
				t.Fatalf("prompt status = %d body=%q", res.status, res.body)
			}
			proxyTestWait(t, 3*time.Second, "ComfyUI drain error published", func() bool {
				state, active, errText, ok := proxyTestPublished(m, "comfyui")
				return ok && state == "unknown" && !active && strings.Contains(errText, tc.want)
			})
			proxyTestWaitLaneFree(t, m, 2*time.Second)
			if m.waiting.Load() != 0 {
				t.Fatalf("waiting = %d after drain error", m.waiting.Load())
			}
		})
	}
}

func TestProxyWebsocketAndMetadataBypassLane(t *testing.T) {
	t.Run("metadata does not queue or change state", func(t *testing.T) {
		firstChunk := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		doRelease := func() { releaseOnce.Do(func() { close(release) }) }
		defer doRelease()

		var metadataHits atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/ps":
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"models":[{"name":"meta-model"}]}`)
			case "/api/generate":
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, "{\"response\":\"part1\"}\n")
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				close(firstChunk)
				<-release
				io.WriteString(w, "{\"response\":\"part2\"}\n")
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
			case "/api/tags", "/api/show", "/v1/models/meta-model", "/health", "/models":
				metadataHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"ok":"metadata"}`)
			default:
				http.NotFound(w, r)
			}
		})
		b, _ := proxyTestNewBackend(t, "ollama", "meta-model", 1024, handler)
		m := proxyTestNewManager(t, b)
		gw := httptest.NewServer(m.gateway(b))
		t.Cleanup(gw.Close)

		streamCh := make(chan proxyTestHTTPResult, 1)
		go func() {
			streamCh <- proxyTestDoHTTP(&http.Client{Timeout: 5 * time.Second}, "POST",
				gw.URL+"/api/generate", `{"model":"meta-model","prompt":"hold lane"}`,
				map[string]string{"Content-Type": "application/json"})
		}()
		select {
		case <-firstChunk:
		case <-time.After(3 * time.Second):
			t.Fatal("stream did not reach backend")
		}
		proxyTestWait(t, time.Second, "ollama busy state while streaming", func() bool {
			state, active, _, ok := proxyTestPublished(m, "ollama")
			return ok && state == "busy" && active
		})

		metadataCases := []struct {
			method string
			target string
			body   string
		}{
			{method: "GET", target: "/api/tags"},
			{method: "GET", target: "/v1/models/meta-model"},
			{method: "GET", target: "/health"},
			{method: "POST", target: "/api/show", body: `{"model":"meta-model"}`},
			{method: "HEAD", target: "/models"},
		}
		for _, tc := range metadataCases {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			var r io.Reader
			if tc.body != "" {
				r = strings.NewReader(tc.body)
			}
			req, err := http.NewRequestWithContext(ctx, tc.method, gw.URL+tc.target, r)
			if err != nil {
				cancel()
				t.Fatalf("new metadata request %s %s: %v", tc.method, tc.target, err)
			}
			resp, err := gw.Client().Do(req)
			if err != nil {
				cancel()
				t.Fatalf("metadata %s %s was blocked by lane: %v", tc.method, tc.target, err)
			}
			raw, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			cancel()
			if readErr != nil {
				t.Fatalf("read metadata %s %s: %v", tc.method, tc.target, readErr)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("metadata %s %s status = %d body=%q", tc.method, tc.target, resp.StatusCode, raw)
			}
			if tc.method != "HEAD" && !strings.Contains(string(raw), "metadata") {
				t.Fatalf("metadata %s %s body = %q", tc.method, tc.target, raw)
			}
			if m.waiting.Load() != 0 {
				t.Fatalf("metadata %s %s queued on lane: waiting=%d", tc.method, tc.target, m.waiting.Load())
			}
		}
		if got, want := metadataHits.Load(), int32(len(metadataCases)); got != want {
			t.Fatalf("metadata backend hits = %d, want %d", got, want)
		}
		if state, active, _, ok := proxyTestPublished(m, "ollama"); !ok || state != "busy" || !active {
			t.Fatalf("metadata changed streaming state to %q active=%v found=%v", state, active, ok)
		}

		doRelease()
		select {
		case res := <-streamCh:
			if res.err != nil {
				t.Fatalf("stream request error: %v", res.err)
			}
			if res.status != http.StatusOK || !strings.Contains(res.body, "part1") || !strings.Contains(res.body, "part2") {
				t.Fatalf("stream result = status %d body %q", res.status, res.body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("stream did not finish after release")
		}
		proxyTestWaitState(t, m, "ollama", "ready", 2*time.Second)
		proxyTestWaitLaneFree(t, m, 2*time.Second)
	})

	t.Run("comfyui websocket and metadata bypass", func(t *testing.T) {
		var mu sync.Mutex
		var wsHit bool
		var wsHost, wsAuth, wsUpgrade string
		var queueCalls atomic.Int32
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ws":
				hj, ok := w.(http.Hijacker)
				if !ok {
					http.Error(w, "hijack unsupported", http.StatusInternalServerError)
					return
				}
				conn, rw, err := hj.Hijack()
				if err != nil {
					return
				}
				mu.Lock()
				wsHit = true
				wsHost = r.Host
				wsAuth = r.Header.Get("Authorization")
				wsUpgrade = r.Header.Get("Upgrade")
				mu.Unlock()
				rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
				rw.WriteString("ws-ok")
				rw.Flush()
				conn.Close()
			case "/history":
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"history":{}}`)
			case "/queue":
				queueCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"queue_running":[],"queue_pending":[]}`)
			default:
				http.NotFound(w, r)
			}
		})
		b, _ := proxyTestNewBackend(t, "comfyui", "comfy-model", 2048, handler)
		m := proxyTestNewManager(t, b)
		gw := httptest.NewServer(m.gateway(b))
		t.Cleanup(gw.Close)

		meta := proxyTestDoHTTP(&http.Client{Timeout: 2 * time.Second}, "GET", gw.URL+"/history", "", nil)
		if meta.err != nil || meta.status != http.StatusOK || !strings.Contains(meta.body, "history") {
			t.Fatalf("ComfyUI metadata = status %d body %q err=%v", meta.status, meta.body, meta.err)
		}
		if state, _, _, ok := proxyTestPublished(m, "comfyui"); !ok || state != "unknown" {
			t.Fatalf("ComfyUI metadata changed state to %q found=%v", state, ok)
		}
		if queueCalls.Load() != 0 {
			t.Fatalf("ComfyUI metadata triggered %d queue discovery calls", queueCalls.Load())
		}

		addr := strings.TrimPrefix(gw.URL, "http://")
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial gateway: %v", err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatalf("set deadline: %v", err)
		}
		upgrade := "GET /ws HTTP/1.1\r\n" +
			"Host: comfyui.example\r\n" +
			"Connection: Upgrade\r\n" +
			"Upgrade: websocket\r\n" +
			"Sec-WebSocket-Version: 13\r\n" +
			"Sec-WebSocket-Key: " + base64.StdEncoding.EncodeToString(make([]byte, 16)) + "\r\n" +
			"Authorization: Bearer client-secret\r\n\r\n"
		if _, err := io.WriteString(conn, upgrade); err != nil {
			t.Fatalf("write upgrade request: %v", err)
		}
		br := bufio.NewReader(conn)
		statusLine, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read websocket status: %v", err)
		}
		if !strings.HasPrefix(statusLine, "HTTP/1.1 101") {
			t.Fatalf("websocket status line = %q, want 101 Switching Protocols", statusLine)
		}
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read websocket headers: %v", err)
			}
			if line == "\r\n" || line == "\n" {
				break
			}
		}
		payload := make([]byte, len("ws-ok"))
		if _, err := io.ReadFull(br, payload); err != nil {
			t.Fatalf("read websocket payload: %v", err)
		}
		if string(payload) != "ws-ok" {
			t.Fatalf("websocket payload = %q, want ws-ok", payload)
		}
		conn.Close()

		mu.Lock()
		hit, gotHost, gotAuth, gotUpgrade := wsHit, wsHost, wsAuth, wsUpgrade
		mu.Unlock()
		if !hit {
			t.Fatal("websocket request did not reach ComfyUI backend")
		}
		if gotHost != "comfyui.example" {
			t.Fatalf("websocket backend Host = %q, want comfyui.example", gotHost)
		}
		if gotAuth != "" {
			t.Fatalf("websocket backend Authorization = %q, want stripped", gotAuth)
		}
		if !strings.EqualFold(gotUpgrade, "websocket") {
			t.Fatalf("websocket backend Upgrade = %q, want websocket", gotUpgrade)
		}
		if queueCalls.Load() != 0 {
			t.Fatalf("websocket triggered %d queue discovery calls", queueCalls.Load())
		}
		if state, active, _, ok := proxyTestPublished(m, "comfyui"); !ok || state != "unknown" || active {
			t.Fatalf("websocket changed state to %q active=%v found=%v", state, active, ok)
		}
		if m.waiting.Load() != 0 || len(m.lane) != 0 {
			t.Fatalf("websocket left waiting=%d lane=%d", m.waiting.Load(), len(m.lane))
		}
	})
}

func TestProxyBlockedLifecyclePaths(t *testing.T) {
	var ollamaHits, prismHits, strataHits, comfyHits atomic.Int32
	ob, _ := proxyTestNewBackend(t, "ollama", "ollama-model", 1024, proxyTestCountingHandler(&ollamaHits))
	pb, _ := proxyTestNewBackend(t, "prism", "prism-model", 1024, proxyTestCountingHandler(&prismHits))
	sb, _ := proxyTestNewBackend(t, "strata", "strata-model", 1024, proxyTestCountingHandler(&strataHits))
	sb.token = "strata-secret"
	cb, _ := proxyTestNewBackend(t, "comfyui", "comfy-model", 2048, proxyTestCountingHandler(&comfyHits))
	m := proxyTestNewManager(t, ob, pb, sb, cb)

	backends := map[string]*backend{"ollama": ob, "prism": pb, "strata": sb, "comfyui": cb}
	hitsMap := map[string]*atomic.Int32{"ollama": &ollamaHits, "prism": &prismHits, "strata": &strataHits, "comfyui": &comfyHits}
	auth := map[string]string{"Authorization": "Bearer strata-secret"}
	jsonHeader := map[string]string{"Content-Type": "application/json"}
	jsonAuth := map[string]string{"Content-Type": "application/json", "Authorization": "Bearer strata-secret"}

	cases := []struct {
		name    string
		backend string
		method  string
		target  string
		body    string
		headers map[string]string
	}{
		{name: "comfy free", backend: "comfyui", method: "POST", target: "/free", body: `{}`, headers: jsonHeader},
		{name: "comfy api free", backend: "comfyui", method: "POST", target: "/api/free", body: `{}`, headers: jsonHeader},
		{name: "comfy free trailing slash", backend: "comfyui", method: "POST", target: "/free/", body: `{}`, headers: jsonHeader},
		{name: "comfy get free", backend: "comfyui", method: "GET", target: "/free"},
		{name: "comfy encoded free", backend: "comfyui", method: "POST", target: "/api/../free", body: `{}`, headers: jsonHeader},
		{name: "ollama create", backend: "ollama", method: "POST", target: "/api/create", body: `{"model":"x"}`, headers: jsonHeader},
		{name: "ollama create slash", backend: "ollama", method: "POST", target: "/api/create/", body: `{"model":"x"}`, headers: jsonHeader},
		{name: "ollama pull", backend: "ollama", method: "POST", target: "/api/pull", body: `{"name":"x"}`, headers: jsonHeader},
		{name: "ollama push", backend: "ollama", method: "POST", target: "/api/push", body: `{"name":"x"}`, headers: jsonHeader},
		{name: "ollama delete", backend: "ollama", method: "POST", target: "/api/delete", body: `{"model":"x"}`, headers: jsonHeader},
		{name: "ollama copy", backend: "ollama", method: "POST", target: "/api/copy", body: `{"source":"a","destination":"b"}`, headers: jsonHeader},
		{name: "ollama blobs", backend: "ollama", method: "POST", target: "/api/blobs/sha256:abc", body: `{}`, headers: jsonHeader},
		{name: "ollama unload", backend: "ollama", method: "POST", target: "/api/unload", body: `{}`, headers: jsonHeader},
		{name: "ollama load", backend: "ollama", method: "POST", target: "/api/load", body: `{}`, headers: jsonHeader},
		{name: "ollama delete tags", backend: "ollama", method: "DELETE", target: "/api/tags"},
		{name: "ollama put chat", backend: "ollama", method: "PUT", target: "/api/chat", body: `{}`, headers: jsonHeader},
		{name: "ollama patch generate", backend: "ollama", method: "PATCH", target: "/api/generate", body: `{}`, headers: jsonHeader},
		{name: "ollama post metadata", backend: "ollama", method: "POST", target: "/api/tags", body: `{}`, headers: jsonHeader},
		{name: "ollama traversal metadata", backend: "ollama", method: "GET", target: "/v1/models/../load"},
		{name: "ollama traversal create", backend: "ollama", method: "GET", target: "/api/tags/../create"},
		{name: "ollama double slash", backend: "ollama", method: "POST", target: "/api/chat//x", body: `{}`, headers: jsonHeader},
		{name: "ollama root post", backend: "ollama", method: "POST", target: "/", body: `{}`, headers: jsonHeader},
		{name: "ollama unknown route", backend: "ollama", method: "POST", target: "/unknown", body: `{}`, headers: jsonHeader},
		{name: "prism load", backend: "prism", method: "POST", target: "/models/load", body: `{"model":"prism-model"}`, headers: jsonHeader},
		{name: "prism unload", backend: "prism", method: "POST", target: "/models/unload", body: `{"model":"prism-model"}`, headers: jsonHeader},
		{name: "prism slot save", backend: "prism", method: "POST", target: "/slots/0?action=save", body: `{"filename":"slot.slot"}`, headers: jsonHeader},
		{name: "prism slot restore", backend: "prism", method: "POST", target: "/slots/0?action=restore", body: `{"filename":"slot.slot"}`, headers: jsonHeader},
		{name: "prism v1 load", backend: "prism", method: "POST", target: "/v1/load", body: `{}`, headers: jsonHeader},
		{name: "prism delete model", backend: "prism", method: "DELETE", target: "/v1/models/prism-model"},
		{name: "strata load", backend: "strata", method: "POST", target: "/v1/load", body: `{}`, headers: jsonAuth},
		{name: "strata unload", backend: "strata", method: "POST", target: "/v1/unload", body: `{}`, headers: jsonAuth},
		{name: "strata models load", backend: "strata", method: "POST", target: "/v1/models/load", body: `{}`, headers: jsonAuth},
		{name: "strata auth only rejected", backend: "strata", method: "POST", target: "/v1/load", body: `{}`, headers: jsonHeader},
		{name: "strata traversal", backend: "strata", method: "POST", target: "/v1/messages/../load", body: `{}`, headers: jsonAuth},
	}
	_ = auth

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := backends[tc.backend]
			hits := hitsMap[tc.backend]
			before := hits.Load()
			rec := proxyTestDoGateway(m, b, tc.method, tc.target, tc.body, tc.headers)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 body=%q", rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", ct)
			}
			if msg := proxyTestErrorBody(t, rec); msg == "" {
				t.Fatal("403 response has empty error message")
			}
			if hits.Load() != before {
				t.Fatalf("blocked route reached backend (%d -> %d)", before, hits.Load())
			}
			if m.waiting.Load() != 0 || len(m.lane) != 0 {
				t.Fatalf("blocked route changed waiting=%d lane=%d", m.waiting.Load(), len(m.lane))
			}
			if state, active, _, ok := proxyTestPublished(m, tc.backend); !ok || state != "unknown" || active {
				t.Fatalf("blocked route changed state to %q active=%v found=%v", state, active, ok)
			}
		})
	}
}

func TestProxyClassifyRejectsMaliciousPaths(t *testing.T) {
	bs := map[string]*backend{
		"ollama":  {Config: Config{Name: "ollama"}},
		"comfyui": {Config: Config{Name: "comfyui"}},
		"prism":   {Config: Config{Name: "prism"}},
		"strata":  {Config: Config{Name: "strata"}},
	}
	cases := []struct {
		name    string
		backend string
		method  string
		path    string
	}{
		{name: "ollama parent traversal", backend: "ollama", method: "GET", path: "/v1/models/../load"},
		{name: "ollama double slash", backend: "ollama", method: "POST", path: "/api/chat//"},
		{name: "ollama dot segment", backend: "ollama", method: "POST", path: "/api/chat/./"},
		{name: "ollama backslash", backend: "ollama", method: "GET", path: "/v1/models\\load"},
		{name: "ollama nul", backend: "ollama", method: "GET", path: "/v1/models\x00load"},
		{name: "comfy free traversal", backend: "comfyui", method: "POST", path: "/api/free/.."},
		{name: "comfy free nul", backend: "comfyui", method: "POST", path: "/free\x00"},
		{name: "prism traversal", backend: "prism", method: "POST", path: "/v1/chat/completions/.."},
		{name: "strata traversal", backend: "strata", method: "POST", path: "/v1/messages\\..\\load"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &http.Request{Method: tc.method, URL: &url.URL{Path: tc.path}}
			job, allowed := classify(bs[tc.backend], req)
			if job || allowed {
				t.Fatalf("classify(%s %s) = job %v allowed %v, want false, false", tc.method, tc.path, job, allowed)
			}
		})
	}
}

func TestProxyRejectsInvalidInferenceRequests(t *testing.T) {
	var chatHits, psHits atomic.Int32
	var mu sync.Mutex
	var chatBody string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			psHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"models":[{"name":"valid-model"}]}`)
		case "/api/chat":
			chatHits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			chatBody = string(raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"done":true}`)
		default:
			http.NotFound(w, r)
		}
	})
	b, _ := proxyTestNewBackend(t, "ollama", "valid-model", 1024, handler)
	m := proxyTestNewManager(t, b)

	jsonModel := func(model string) string {
		raw, err := json.Marshal(map[string]any{"model": model})
		if err != nil {
			t.Fatalf("marshal model: %v", err)
		}
		return string(raw)
	}
	longModel := strings.Repeat("a", 513)
	cases := []struct {
		name    string
		target  string
		body    string
		headers map[string]string
	}{
		{name: "invalid json", target: "/api/chat", body: "{"},
		{name: "array body", target: "/api/chat", body: "[]"},
		{name: "null body", target: "/api/chat", body: "null"},
		{name: "model not string", target: "/api/chat", body: `{"model":123}`},
		{name: "compressed body", target: "/api/chat", body: `{"model":"valid-model"}`, headers: map[string]string{"Content-Encoding": "gzip"}},
		{name: "model too long", target: "/api/chat", body: jsonModel(longModel)},
		{name: "model newline", target: "/api/chat", body: jsonModel("bad\nmodel")},
		{name: "model nul", target: "/api/chat", body: jsonModel("bad\x00model")},
		{name: "conflicting query model", target: "/api/chat?model=other", body: `{"model":"valid-model"}`},
		{name: "query only different model", target: "/api/chat?model=other", body: `{"messages":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := proxyTestDoGateway(m, b, "POST", tc.target, tc.body, tc.headers)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 body=%q", rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("Content-Type = %q, want application/json", ct)
			}
			if msg := proxyTestErrorBody(t, rec); msg == "" {
				t.Fatal("400 response has empty error message")
			}
			if chatHits.Load() != 0 || psHits.Load() != 0 {
				t.Fatalf("invalid request reached backend: chat=%d ps=%d", chatHits.Load(), psHits.Load())
			}
			if m.waiting.Load() != 0 || len(m.lane) != 0 {
				t.Fatalf("invalid request left waiting=%d lane=%d", m.waiting.Load(), len(m.lane))
			}
			if state, _, _, ok := proxyTestPublished(m, "ollama"); !ok || state != "unknown" {
				t.Fatalf("invalid request changed state to %q found=%v", state, ok)
			}
		})
	}

	rec := proxyTestDoGateway(m, b, "POST", "/api/chat?model=valid-model", `{"messages":[]}`, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid request status = %d body=%q", rec.Code, rec.Body.String())
	}
	if chatHits.Load() != 1 {
		t.Fatalf("valid request backend hits = %d, want 1", chatHits.Load())
	}
	mu.Lock()
	captured := chatBody
	mu.Unlock()
	var fields map[string]any
	if err := json.Unmarshal([]byte(captured), &fields); err != nil {
		t.Fatalf("rewritten body %q invalid JSON: %v", captured, err)
	}
	if fields["model"] != "valid-model" || fields["keep_alive"] != float64(-1) {
		t.Fatalf("rewritten body = %v, want model valid-model keep_alive -1", fields)
	}
	proxyTestWaitState(t, m, "ollama", "ready", time.Second)
	proxyTestWaitLaneFree(t, m, time.Second)
}

func TestProxyAdmissionFailuresReleaseLaneAndSetNotice(t *testing.T) {
	t.Run("paused", func(t *testing.T) {
		var hits atomic.Int32
		b, _ := proxyTestNewBackend(t, "ollama", "admit-model", 1024, proxyTestCountingHandler(&hits))
		m := proxyTestNewManager(t, b)
		m.paused = true
		rec := proxyTestDoGateway(m, b, "POST", "/api/chat", `{"model":"admit-model"}`, map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("paused status = %d, want 503 body=%q", rec.Code, rec.Body.String())
		}
		if msg := proxyTestErrorBody(t, rec); !strings.Contains(msg, "GPU admission paused") {
			t.Fatalf("paused error = %q", msg)
		}
		if hits.Load() != 0 {
			t.Fatalf("paused request reached backend %d times", hits.Load())
		}
		if notice := proxyTestPublishedNotice(m); !strings.Contains(notice, "GPU admission paused") {
			t.Fatalf("paused notice = %q", notice)
		}
		if m.waiting.Load() != 0 || len(m.lane) != 0 {
			t.Fatalf("paused left waiting=%d lane=%d", m.waiting.Load(), len(m.lane))
		}
		proxyTestWaitLaneFree(t, m, time.Second)
	})

	t.Run("telemetry error", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/ps" {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"models":[]}`)
				return
			}
			http.NotFound(w, r)
		})
		b, _ := proxyTestNewBackend(t, "ollama", "admit-model", 1024, handler)
		m := proxyTestNewManager(t, b)
		m.memory = func() (Memory, error) { return Memory{}, errors.New("vram telemetry down") }
		rec := proxyTestDoGateway(m, b, "POST", "/api/chat", `{"model":"admit-model"}`, map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("telemetry error status = %d, want 503 body=%q", rec.Code, rec.Body.String())
		}
		if msg := proxyTestErrorBody(t, rec); !strings.Contains(msg, "vram telemetry down") {
			t.Fatalf("telemetry error = %q", msg)
		}
		if notice := proxyTestPublishedNotice(m); !strings.Contains(notice, "vram telemetry down") {
			t.Fatalf("telemetry notice = %q", notice)
		}
		if m.waiting.Load() != 0 || len(m.lane) != 0 {
			t.Fatalf("telemetry error left waiting=%d lane=%d", m.waiting.Load(), len(m.lane))
		}
		proxyTestWaitLaneFree(t, m, time.Second)

		m.memory = proxyTestMemoryOK
		proxyTestDoGateway(m, b, "GET", "/api/ps", "", nil)
		if len(m.lane) != 0 {
			t.Fatalf("metadata after telemetry error occupied lane: %d", len(m.lane))
		}
	})

	t.Run("discover error", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "ps failed", http.StatusInternalServerError)
		})
		b, _ := proxyTestNewBackend(t, "ollama", "admit-model", 1024, handler)
		m := proxyTestNewManager(t, b)
		rec := proxyTestDoGateway(m, b, "POST", "/api/chat", `{"model":"admit-model"}`, map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("discover error status = %d, want 503 body=%q", rec.Code, rec.Body.String())
		}
		if msg := proxyTestErrorBody(t, rec); !strings.Contains(msg, "ollama /api/ps: HTTP 500") {
			t.Fatalf("discover error = %q", msg)
		}
		state, active, errText, ok := proxyTestPublished(m, "ollama")
		if !ok || state != "unknown" || active || !strings.Contains(errText, "ollama /api/ps: HTTP 500") {
			t.Fatalf("discover published state=%q active=%v err=%q found=%v", state, active, errText, ok)
		}
		proxyTestWaitLaneFree(t, m, time.Second)
		if m.waiting.Load() != 0 {
			t.Fatalf("discover error left waiting=%d", m.waiting.Load())
		}
	})

	t.Run("model exceeds physical vram", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/ps" {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"models":[]}`)
				return
			}
			http.NotFound(w, r)
		})
		b, _ := proxyTestNewBackend(t, "ollama", "huge-model", 8192, handler)
		m := proxyTestNewManager(t, b)
		rec := proxyTestDoGateway(m, b, "POST", "/api/chat", `{"model":"huge-model"}`, map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("oversized peak status = %d, want 503 body=%q", rec.Code, rec.Body.String())
		}
		if msg := proxyTestErrorBody(t, rec); !strings.Contains(msg, "exceeds physical VRAM") {
			t.Fatalf("oversized peak error = %q", msg)
		}
		proxyTestWaitLaneFree(t, m, time.Second)
		if m.waiting.Load() != 0 {
			t.Fatalf("oversized peak left waiting=%d", m.waiting.Load())
		}
	})

	t.Run("backend unavailable metadata 502", func(t *testing.T) {
		var hits atomic.Int32
		b, srv := proxyTestNewBackend(t, "ollama", "admit-model", 1024, proxyTestCountingHandler(&hits))
		m := proxyTestNewManager(t, b)
		srv.Close()
		rec := proxyTestDoGateway(m, b, "GET", "/api/tags", "", nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("unavailable metadata status = %d, want 502 body=%q", rec.Code, rec.Body.String())
		}
		if msg := proxyTestErrorBody(t, rec); !strings.Contains(msg, "backend unavailable") {
			t.Fatalf("unavailable metadata error = %q", msg)
		}
		if hits.Load() != 0 {
			t.Fatalf("unavailable backend handler ran %d times", hits.Load())
		}
		if m.waiting.Load() != 0 || len(m.lane) != 0 {
			t.Fatalf("unavailable metadata left waiting=%d lane=%d", m.waiting.Load(), len(m.lane))
		}
	})
}

func TestProxyStrataAuthorization(t *testing.T) {
	var mu sync.Mutex
	loaded := false
	var controlAuths []string
	var inferenceAuth, inferenceBody string
	var calls int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		auth := r.Header.Get("Authorization")
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/status":
			mu.Lock()
			controlAuths = append(controlAuths, auth)
			isLoaded := loaded
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if isLoaded {
				io.WriteString(w, `{"loaded":true}`)
			} else {
				io.WriteString(w, `{"loaded":false}`)
			}
		case "/v1/load":
			raw, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || len(raw) == 0 {
				http.Error(w, "bad load request", http.StatusBadRequest)
				return
			}
			mu.Lock()
			controlAuths = append(controlAuths, auth)
			loaded = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{}`)
		case "/v1/messages":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			inferenceAuth = auth
			inferenceBody = string(raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"msg-1"}`)
		default:
			http.NotFound(w, r)
		}
	})
	b, _ := proxyTestNewBackend(t, "strata", "strata-model", 1024, handler)
	b.token = "strata-secret"
	m := proxyTestNewManager(t, b)

	cases := []struct {
		name   string
		header string
	}{
		{name: "missing"},
		{name: "wrong", header: "Bearer wrong-secret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{"Content-Type": "application/json"}
			if tc.header != "" {
				headers["Authorization"] = tc.header
			}
			rec := proxyTestDoGateway(m, b, "POST", "/v1/messages", `{"model":"strata-model"}`, headers)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("strata auth status = %d, want 401 body=%q", rec.Code, rec.Body.String())
			}
			if msg := proxyTestErrorBody(t, rec); !strings.Contains(msg, "invalid backend authorization") {
				t.Fatalf("strata auth error = %q", msg)
			}
			mu.Lock()
			gotCalls := calls
			mu.Unlock()
			if gotCalls != 0 {
				t.Fatalf("unauthorized strata request reached backend %d times", gotCalls)
			}
			if m.waiting.Load() != 0 || len(m.lane) != 0 {
				t.Fatalf("unauthorized strata left waiting=%d lane=%d", m.waiting.Load(), len(m.lane))
			}
			if state, _, _, ok := proxyTestPublished(m, "strata"); !ok || state != "unknown" {
				t.Fatalf("unauthorized strata changed state to %q found=%v", state, ok)
			}
		})
	}

	rec := proxyTestDoGateway(m, b, "POST", "/v1/messages",
		`{"model":"strata-model","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Content-Type": "application/json", "Authorization": "Bearer strata-secret"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "msg-1") {
		t.Fatalf("authorized strata = status %d body=%q", rec.Code, rec.Body.String())
	}
	mu.Lock()
	gotAuth, gotBody, gotControl := inferenceAuth, inferenceBody, append([]string(nil), controlAuths...)
	mu.Unlock()
	if gotAuth != "Bearer strata-secret" {
		t.Fatalf("strata inference auth = %q", gotAuth)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(gotBody), &fields); err != nil || fields["model"] != "strata-model" {
		t.Fatalf("strata inference body = %q err=%v", gotBody, err)
	}
	if len(gotControl) < 2 {
		t.Fatalf("strata control calls = %v, want load and status", gotControl)
	}
	for _, a := range gotControl {
		if a != "Bearer strata-secret" {
			t.Fatalf("strata control Authorization = %q, want Bearer strata-secret", a)
		}
	}
	proxyTestWaitState(t, m, "strata", "ready", time.Second)
	proxyTestWaitLaneFree(t, m, time.Second)
	if m.waiting.Load() != 0 {
		t.Fatalf("strata left waiting=%d", m.waiting.Load())
	}
}

func TestStrataRejectsConflictingModel(t *testing.T) {
	b := &backend{Config: Config{Name: "strata", Model: "configured"}}
	r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"other"}`))
	if _, err := modelRequest(b, r); err == nil {
		t.Fatal("accepted a different model than the budgeted one")
	}
}

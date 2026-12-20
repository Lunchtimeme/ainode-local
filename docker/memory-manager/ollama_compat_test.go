package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func compatFixture(next http.HandlerFunc) http.Handler {
	b := &backend{Config: Config{Name: "llm", Model: "other", Peaks: map[string]int{"z:latest": 2, "abc": 1}}, state: "ready", model: "abc"}
	return newManager([]*backend{b}, Policy{}).ollamaCompat(b, next)
}
func compatDo(h http.Handler, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	method := "POST"
	if body == "" {
		method = "GET"
	}
	h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}
func TestOllamaCompatDiscovery(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(204) })
	h := compatFixture(next)
	for _, tc := range []struct {
		path, body        string
		code              int
		contains, exclude string
	}{
		{"/api/tags", "", 200, `"name":"z:latest"`, "other"},
		{"/api/ps", "", 200, `"name":"abc"`, "z:latest"},
		{"/api/show", `{"name":"z"}`, 200, `"model":"z:latest"`, "other"},
		{"/api/version", "", 200, "version", "error"},
		{"/api/chat", `{"model":"abc"}`, 400, "error", "choices"},
		{"/api/chat", `{"model":"other"}`, 404, "error", "choices"},
		{"/api/generate", `{"model":"abc","keep_alive":0}`, 400, "error", "choices"},
		{"/api/pull", `{}`, 403, "error", "choices"},
		{"/api/chat", "", 405, "error", "choices"},
		{"/api/embed", `{`, 400, "error", "choices"},
	} {
		w := compatDo(h, tc.path, tc.body)
		if w.Code != tc.code || !json.Valid(w.Body.Bytes()) || !strings.Contains(w.Body.String(), tc.contains) || strings.Contains(w.Body.String(), tc.exclude) {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body)
		}
	}
	compatDo(h, "/v1/models", "")
	compatDo((&manager{}).ollamaCompat(&backend{Config: Config{Name: "ollama"}}, next), "/api/chat", `{}`)
	if calls != 2 {
		t.Fatal(calls)
	}
}
func TestOllamaCompatGateway(t *testing.T) {
	for _, tc := range []struct {
		path, body, target string
		fields             []string
		reply, want        string
	}{
		{"chat", `{"messages":[{"role":"user","content":"see","images":["iVBORw0KGgo="]},{"role":"assistant","tool_calls":[{"function":{"name":"f","arguments":{"a":2}}}]},{"role":"tool","tool_name":"f","content":"ok"}],"tools":[{"type":"function"}],"options":{"num_predict":42,"temperature":0,"num_ctx":123},"format":"json"`, "chat/completions", []string{"data:image/png;base64,", `"tool_call_id":"call_1_0"`, `"arguments":"{\"a\":2}"`, `"tools":`, `"max_tokens":42`, `"temperature":0`, `"type":"json_object"`}, `{"choices":[{"message":{"content":"hi","reasoning_content":"why"}}]}`, `"thinking":"why"`},
		{"generate", `{"system":"instruction","prompt":"hello"`, "chat/completions", []string{`"role":"system"`, `"content":"hello"`}, `{"choices":[{"message":{"content":"ok"}}]}`, `"response":"ok"`},
		{"generate", `{"raw":true,"prompt":"hello"`, "completions", []string{`"prompt":"hello"`}, `{"choices":[{"text":"ok"}]}`, `"response":"ok"`},
		{"embed", `{"input":["a","b"]`, "embeddings", []string{`"input":["a","b"]`}, `{"data":[{"embedding":[2],"index":1},{"embedding":[1],"index":0}]}`, `"embeddings":[[1],[2]]`},
		{"embeddings", `{"prompt":"hello"`, "embeddings", []string{`"input":"hello"`}, `{"data":[{"embedding":[3]}]}`, `"embedding":[3]`},
	} {
		calls := 0
		h := compatFixture(func(w http.ResponseWriter, r *http.Request) {
			calls++
			data, _ := io.ReadAll(r.Body)
			if r.URL.Path != "/v1/"+tc.target || r.Method != "POST" || r.ContentLength != int64(len(data)) || !json.Valid(data) || strings.Contains(string(data), "keep_alive") || strings.Contains(string(data), "num_ctx") {
				t.Fatal(r.URL, string(data))
			}
			for _, field := range append(tc.fields, `"model":"abc"`) {
				if !strings.Contains(string(data), field) {
					t.Errorf("missing %s: %s", field, data)
				}
			}
			io.WriteString(w, tc.reply)
		})
		w := compatDo(h, "/api/"+tc.path, tc.body+`,"model":"abc:latest","keep_alive":0,"stream":false}`)
		if calls != 1 || w.Code != 200 || !json.Valid(w.Body.Bytes()) || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body)
		}
	}
}
func TestOllamaCompatStream(t *testing.T) {
	dst := httptest.NewRecorder()
	h := compatFixture(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(data), `"stream":true`) {
			t.Fatal(string(data))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, ": ping\n\ndata: {\"cho")
		io.WriteString(w, "ices\":[{\"delta\":{\"content\":\"hi\"}}]}\r\n\r\n")
		if !dst.Flushed || !strings.Contains(dst.Body.String(), `"done":false`) {
			t.Fatal("not streamed")
		}
		io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"test","arguments":"{\"x\":"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"3}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"completion_tokens":9}}

data: [DONE]

`)
	})
	h.ServeHTTP(dst, httptest.NewRequest("POST", "/api/chat", strings.NewReader(`{"model":"abc","messages":[{"role":"user","content":"hello"}]}`)))
	lines := strings.Split(strings.TrimSpace(dst.Body.String()), "\n")
	if dst.Header().Get("Content-Type") != "application/x-ndjson" || len(lines) != 3 || !json.Valid([]byte(lines[1])) || !strings.Contains(lines[1], `"arguments":{"x":3}`) || !strings.Contains(lines[2], `"done":true`) || !strings.Contains(lines[2], `"eval_count":9`) {
		t.Fatal(dst.Body)
	}
}
func TestOllamaCompatErrors(t *testing.T) {
	for _, tc := range []struct {
		code  int
		reply string
		want  int
		msg   string
	}{
		{503, `{"error":"queue full"}`, 503, "queue full"},
		{400, `{"error":{"message":"bad"}}`, 400, "bad"},
		{200, "data: invalid\n", 502, "error"},
		{200, `data: {"choices":[{"delta":{"content":"started"}}]}` + "\n", 200, "incomplete"},
	} {
		h := compatFixture(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.code); io.WriteString(w, tc.reply) })
		w := compatDo(h, "/api/generate", `{"model":"abc","prompt":"hi"}`)
		if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.msg) || strings.Contains(w.Body.String(), `"done":true`) {
			t.Fatal(w.Code, w.Body)
		}
	}
}

func TestOllamaCompatInterrupted(t *testing.T) {
	h := compatFixture(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `data: {"choices":[{"delta":{"content":"partial"}}]}`+"\n")
		panic(http.ErrAbortHandler)
	})
	w := compatDo(h, "/api/generate", `{"model":"abc","prompt":"hi"}`)
	if !strings.Contains(w.Body.String(), `"response":"partial"`) || !strings.Contains(w.Body.String(), `"error":"gateway response interrupted"`) {
		t.Fatal(w.Body)
	}
}

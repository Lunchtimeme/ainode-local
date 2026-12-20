package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Run the test binary as a stand-in for either fork, with real argv and env.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) != "llama-server" {
		os.Exit(m.Run())
	}
	if !strings.HasPrefix(os.Getenv("LD_LIBRARY_PATH"), filepath.Dir(os.Args[0])+":") {
		os.Exit(2)
	}
	if slices.Contains(os.Args, "exit") {
		os.Exit(1)
	}
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if slices.Contains(os.Args, "hang") {
			w.WriteHeader(503)
		}
	})
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/crash" {
			os.Exit(1)
		}
		body, _ := io.ReadAll(r.Body)
		fmt.Fprint(w, r.URL.RequestURI())
		w.(http.Flusher).Flush()
		w.Write(body)
	})
	http.ListenAndServe("127.0.0.1:"+os.Args[slices.Index(os.Args, "--port")+1], nil)
	os.Exit(3)
}

const registry = `version = 1
[first]
model = /models/a file.gguf
flash-attn = true
jinja = true
no-mmproj-offload = true
spec-draft-backend-sampling = true
chat-template-file = /templates/test.jinja
[second]
runtime = prism
model = b
embedding = true
fit = false
`

func setup(t *testing.T) (*supervisor, func(string)) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("LD_LIBRARY_PATH", "/test")
	t.Setenv("AINODE_LLM_BACKEND", "vulkan")
	t.Setenv("AINODE_LLM_RUNTIME", "")
	ctx, cancel := context.WithCancel(t.Context())
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	listener.Close()
	if err != nil {
		t.Fatal(err)
	}
	s := &supervisor{ctx: ctx, port: port, path: root + "/models.ini", root: root, timeout: 3 * time.Second}
	t.Cleanup(func() { cancel(); s.shutdown() })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, runtime := range []string{"prism", "llamacpp"} {
		dir := root + "/" + runtime
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(exe, dir+"/llama-server"); err != nil {
			t.Fatal(err)
		}
	}
	write := func(text string) {
		if err := os.WriteFile(s.path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(registry)
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	return s, write
}

func TestRegistry(t *testing.T) {
	s, write := setup(t)
	a, b := s.models["first"], s.models["second"]
	if a.runtime != "llamacpp" || b.runtime != "prism" || !slices.Equal(a.args, []string{"--model", "/models/a file.gguf", "--flash-attn", "on", "--jinja", "--no-mmproj-offload", "--spec-draft-backend-sampling", "--chat-template-file", "/templates/test.jinja"}) || !slices.Equal(b.args, []string{"--model", "b", "--embedding", "--fit", "off"}) {
		t.Fatal(a, b)
	}
	t.Setenv("AINODE_LLM_RUNTIME", "prism")
	if s.reload() != nil || s.models["first"].runtime != "prism" {
		t.Fatal("default runtime")
	}
	t.Setenv("AINODE_LLM_BACKEND", "rocm")
	t.Setenv("AINODE_LLM_RUNTIME", "llamacpp")
	if s.reload() != nil || s.models["first"].runtime != "prism" {
		t.Fatal("ROCm requires Prism")
	}
	for _, bad := range []string{registry + "[a:latest]\nmodel=x", "version=2", "[a]\nmodel=x", registry + "host=evil", registry + "[first]\nmodel=dup", registry + "[*]\nmodel=x", registry + "[a]\nruntime=prism", registry + "[a]\nmodel=x\nruntime=../other", registry + "embedding=true"} {
		write(bad)
		if s.reload() == nil || len(s.models) != 2 {
			t.Fatal("non-atomic or accepted invalid registry")
		}
	}
}

func request(t *testing.T, s *supervisor, path, body string, code int) string {
	t.Helper()
	method := "GET"
	if body != "" {
		method = "POST"
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if w.Code != code {
		t.Fatalf("%s: %d want %d: %s", path, w.Code, code, w.Body.String())
	}
	return w.Body.String()
}

func TestLifecycle(t *testing.T) {
	s, write := setup(t)
	const first = `{"model":"first"}`
	const second = `{"model":"second"}`
	request(t, s, "/completion", first, 503)
	request(t, s, "/models/load", first, 200)
	request(t, s, "/models/load", second, 409)
	request(t, s, "/models/unload", second, 409)
	write(strings.Replace(registry, "model = b", "model = changed", 1))
	request(t, s, "/models?reload=1", "", 409)
	write(registry + "[new]\nmodel=c")
	list := request(t, s, "/models?reload=1", "", 200)
	if !strings.Contains(list, `"value":"loaded"`) || !strings.Contains(list, `"id":"new"`) {
		t.Fatal(list)
	}
	for _, action := range []string{"save", "restore"} {
		path := "/slots/0?action=" + action + "&model=first"
		body := `{"model":"first","filename":"x"}`
		if result := request(t, s, path, body, 200); result != path+body {
			t.Fatal(result)
		}
	}
	request(t, s, "/models/unload", first, 200)
	request(t, s, "/models/load", second, 200)
	request(t, s, "/crash", "", 502)
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(request(t, s, "/v1/models", "", 200), `"value":"failed"`) {
		if time.Now().After(deadline) {
			t.Fatal("missing exit status")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFailure(t *testing.T) {
	s, write := setup(t)
	s.timeout = 500 * time.Millisecond
	for _, mode := range []string{"exit", "hang"} {
		write("version=1\n[test]\nmodel=" + mode)
		if err := s.reload(); err != nil {
			t.Fatal(err)
		}
		request(t, s, "/models/load", `{"model":"test"}`, 502)
		if s.current != nil || s.status["test"] != "failed" {
			t.Fatal("child not reaped")
		}
	}
}

func TestShutdownDuringLoad(t *testing.T) {
	s, write := setup(t)
	write("version=1\n[test]\nmodel=hang")
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	s.ctx = ctx
	done := make(chan error, 1)
	go func() { _, err := s.change(context.Background(), "test", true); done <- err }()
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(request(t, s, "/models", "", 200), `"value":"loading"`) {
		if time.Now().After(deadline) {
			t.Fatal("not loading")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	s.shutdown()
	if <-done == nil || s.current != nil {
		t.Fatal("shutdown did not stop load")
	}
}

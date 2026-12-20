package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestModelfileValidation(t *testing.T) {
	for _, id := range []string{"a]\n[evil", "*", "../id", "two words", "name=foo", strings.Repeat("a", 129)} {
		if presetID.MatchString(id) {
			t.Errorf("accepted id %q", id)
		}
	}
	for _, path := range []string{
		"./a.gguf",
		"/etc/a.gguf",
		"/models/a/../b.gguf",
		"/models/a//b.gguf",
		"/models/a.ini",
		"/models/a;bad.gguf",
		"/models/a\n[evil].gguf",
		"/blobs/file.gguf",
		"/blobs/sha256-a=1",
	} {
		if err := checkGGUF(path); err == nil || !strings.Contains(err.Error(), "expected /models/") {
			t.Errorf("unsafe path reached filesystem %q: %v", path, err)
		}
	}
	for _, line := range []string{
		"SYSTEM x",
		"PARAMETER stop x",
		"PARAMETER num_ctx 0",
		"PARAMETER num_gpu -2",
		"PARAMETER top_p 1.1",
		"PARAMETER temperature NaN",
		"PARAMETER min_p 1e999",
		"PARAMETER seed +1",
		"PARAMETER repeat_penalty 0",
		"PARAMETER top_k 1\n# ainode: top-k = 2",
		"# ainode: no-mmproj = yes",
		"# ainode: flash-attn = auto;evil",
		"# ainode: pooling = mean\r[other]",
		"# ainode: slot-save-path = /tmp",
		"# ainode: parallel = 2",
		"# ainode: model = foo",
		"# ainode: cache-type-k = xyz",
		"# ainode: mmproj = /etc/passwd",
		"# ainode: broken",
		"# comment\x00",
	} {
		if _, err := compileModelfile("new", line); err == nil || err.Error() == "missing FROM path" {
			t.Errorf("accepted %q", line)
		}
	}
}

func TestRejectWritableGGUF(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "*.gguf")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err = file.WriteAt([]byte("GGUF"), 0); err != nil {
		t.Fatal(err)
	}
	if err := validateGGUF(file); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("writable GGUF: %v", err)
	}
}

func TestRegistryAppendUndo(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LLM_REGISTRY_DIR", dir)
	path := filepath.Join(dir, "models.ini")
	undo, err := appendRegistry("abc", "\n[abc]\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = appendRegistry("abc", "\n[abc]\n"); err == nil {
		t.Fatal("accepted duplicate ID")
	}
	if err = undo(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("registry leftovers", entries, err)
	}
	if err = os.Symlink("missing", path); err != nil {
		t.Fatal(err)
	}
	if _, err = appendRegistry("abc", "\n[abc]\n"); err == nil {
		t.Fatal("accepted registry symlink")
	}
}

// Run with a read-only /models/test.gguf and /blobs/sha256-abc containing
// GGUF magic, /models/link.gguf symlinked to test.gguf and a bad.gguf text file.
func TestModelfileEnrollment(t *testing.T) {
	if os.Getenv("TEST_GGUF_MOUNTS") != "1" {
		t.Skip("requires isolated read-only GGUF fixtures")
	}
	const text = "FROM /models/test.gguf\r\n# comment\nPARAMETER num_ctx 4096\nPARAMETER temperature .5\n# ainode: mmproj = /blobs/sha256-abc\n# ainode: flash-attn = AUTO"
	for _, bad := range []string{
		"FROM /models/bad.gguf",
		"FROM /models/link.gguf",
		"FROM /models/absent.gguf", text + "\nFROM /models/test.gguf", text + "\n[other]", text + "\n# ainode: ctx-size = 1",
	} {
		if _, err := compileModelfile("new", bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	const old = "version = 1\n\n[old]\nmodel = /models/original.gguf"
	const added = "\n\n[new.1]\nmodel = /models/test.gguf\nctx-size = 4096\ntemp = .5\nmmproj = /blobs/sha256-abc\nflash-attn = auto\nparallel = 1\ncache-ram = 0\nslot-save-path = /slots/llm\n"
	for _, fail := range []string{"success", "reload", "verification", "persistence", "duplicate", "wrong router"} {
		t.Run(fail, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("LLM_REGISTRY_DIR", dir)
			path := filepath.Join(dir, "models.ini")
			if err := os.WriteFile(path, []byte(old), 0640); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var calls []string
			router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.Method+" "+r.URL.RequestURI())
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Error(err)
				}
				if r.URL.Path == "/models" && len(calls) > 1 {
					if string(raw) != old {
						t.Error("rollback reload saw modified registry")
					}
					return
				}
				if string(raw) != old+added {
					t.Errorf("unexpected preset %q", raw)
				}
				if r.URL.Path == "/models" {
					if fail == "reload" {
						w.WriteHeader(500)
					}
					return
				}
				if fail == "verification" {
					fmt.Fprint(w, `{"data":[]}`)
					return
				}
				fmt.Fprint(w, `{"data":[{"id":"new.1","status":{"value":"unloaded"}}]}`)
			}))
			defer router.Close()
			cfg := Config{Name: "llm", URL: router.URL, Model: "base"}
			if fail == "wrong router" {
				cfg.Name = "prism"
			}
			b := &backend{Config: cfg}
			m := newManager([]*backend{b}, Policy{})
			m.dir = t.TempDir()
			if fail == "persistence" {
				m.dir = filepath.Join(m.dir, "absent")
			}
			a := enrollment{Name: cfg.Name, Model: "new.1", Peak: 1024, Modelfile: text}
			if fail == "duplicate" {
				a.Model = "old"
			}
			body, _ := json.Marshal(a)
			req := httptest.NewRequest("POST", "/api/enroll", strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer test")
			w := httptest.NewRecorder()
			m.admin("test").ServeHTTP(w, req)
			const reload = "GET /models?reload=1"
			wantCalls := reload + ",GET /v1/models"
			want := old
			saved := filepath.Join(m.dir, "enrollments.json")
			if fail == "success" {
				if w.Code != 200 || b.Peaks[a.Model] != 1024 {
					t.Fatalf("enroll %d %s", w.Code, w.Body)
				}
				want += added
				data, err := os.ReadFile(saved)
				if err != nil || strings.Contains(string(data), "modelfile") {
					t.Fatal("unexpected enrollment persistence", err)
				}
				restarted := &backend{Config: cfg}
				next := newManager([]*backend{restarted}, Policy{})
				next.dir = m.dir
				if err := next.readEnrollments(); err != nil || restarted.Peaks[a.Model] != 1024 {
					t.Fatal("restart", err)
				}
			} else {
				if w.Code != 409 || len(m.enrolled) != 0 || len(b.Peaks) != 0 {
					t.Fatal("failed enrollment changed state", w.Code)
				}
				if _, err := os.Stat(saved); !os.IsNotExist(err) {
					t.Fatal("unexpected persisted enrollment")
				}
				switch fail {
				case "duplicate", "wrong router":
					wantCalls = ""
				case "reload":
					wantCalls = reload + "," + reload
				default:
					wantCalls += "," + reload
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if got := strings.Join(calls, ","); got != wantCalls {
				t.Fatalf("got %s; expected %s: %s", got, wantCalls, w.Body)
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) != want {
				t.Errorf("registry %q: %v", raw, err)
			}
		})
	}
}

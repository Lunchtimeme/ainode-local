package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDashboardContract(t *testing.T) {
	b, f := managerTestNewPrism(t, "small", 1024, map[string]int{"large": 2048})
	m := newManager([]*backend{b}, Policy{Reserve: 512, Idle: 600})
	m.memory = managerTestMemory(8192, 0, 16384)
	key := strings.Repeat("x", 40)
	h := m.admin(key)
	request := func(method, path, body string, auth bool, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), key) {
			t.Fatalf("unexpected %s response: %d", path, w.Code)
		}
		return w.Body.String()
	}
	for _, path := range []string{"/", "/app.js", "/style.css"} {
		request("GET", path, "", false, 200)
	}
	request("GET", "/api/status?token="+key, "", false, 401)
	request("POST", "/api/action", `{"action":"pause"}`, false, 401)
	request("POST", "/api/policy", `{"reserve_mib":0}`, false, 401)
	request("POST", "/api/policy", `{"idle_seconds":45}`, true, 200)
	request("POST", "/api/policy", `{"park_models":true}`, true, 409)
	request("POST", "/api/policy", `{"idle_second":1}`, true, 409)
	if m.policy.Reserve != 512 || m.policy.Idle != 45 || m.paused {
		t.Fatal("partial policy reset safety limits or unauthorized mutation")
	}
	request("POST", "/api/action", `{"action":"load","name":"prism","model":"unknown"}`, true, 409)
	request("POST", "/api/action", `{"action":"load","name":"prism","model":"large"}`, true, 200)
	if f.loadedModel() != "large" || !strings.Contains(request("GET", "/api/status", "", true, 200), `"models":["small","large"]`) {
		t.Fatal("manual selector did not load advertised model")
	}
	request("POST", "/api/action", `{"action":"release"}`, true, 200)
	if f.loadedModel() != "" {
		t.Fatal("release failed")
	}
}

func TestReturnToParkedModelWithOneSlot(t *testing.T) {
	b, f := managerTestNewPrism(t, "a", 1024, map[string]int{"b": 1024})
	f.setSaveSize(1024)
	m := newManager([]*backend{b}, Policy{ParkModels: 1, ParkMiB: 8})
	m.memory = managerTestMemory(8192, 0, 16384)
	for _, id := range []string{"a", "b", "a"} {
		if err := m.action(context.Background(), "load", "prism", id); err != nil {
			t.Fatal(err)
		}
	}
	calls := f.slotCalls()
	if len(calls) != 2 || calls[0].Action != "save" || calls[1].Action != "restore" || calls[0].File != calls[1].File || len(m.slots) != 0 {
		t.Fatal("returning context displaced by outgoing context")
	}
}

func TestOrphanCleanupIsScoped(t *testing.T) {
	dir := t.TempDir()
	owned := "ainode-" + strings.Repeat("a", 32) + ".slot"
	for _, name := range []string{owned, "other.slot"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := clearOrphans(dir); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 || files[0].Name() != "other.slot" {
		t.Fatal("incorrect orphan cleanup")
	}
}

func TestEnrollmentAndDropAll(t *testing.T) {
	b, f := managerTestNewPrism(t, "base", 1024, nil)
	f.setLoaded("extra")
	m := newManager([]*backend{b}, Policy{ParkModels: 2, ParkMiB: 8})
	m.dir = t.TempDir()
	m.memory = managerTestMemory(8192, 0, 16384)
	ctx := context.Background()
	a := enrollment{Name: "prism", Model: "extra", Peak: 2048}
	if err := m.enroll(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := m.enroll(ctx, a); err == nil {
		t.Fatal("accepted duplicate")
	}
	a.Model = "missing"
	if err := m.enroll(ctx, a); err == nil {
		t.Fatal("accepted missing model")
	}
	b2, _ := managerTestNewPrism(t, "base", 1024, nil)
	m2 := newManager([]*backend{b2}, m.policy)
	m2.dir = m.dir
	if err := m2.readEnrollments(); err != nil || b2.peak("extra") != 2048 {
		t.Fatal("did not persist enrollment", err)
	}
	if err := m.action(ctx, "load", "prism", "base"); err != nil || len(m.slots) != 1 {
		t.Fatal("expected parked model", err)
	}
	path := filepath.Join(b.Slots, m.slots[0].file)
	if err := m.action(ctx, "drop-all", "", ""); err != nil || len(m.slots) != 0 || f.loadedModel() != "base" {
		t.Fatal("drop-all affected resident model or failed", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("parked file remains")
	}
}
func TestRouterOrigin(t *testing.T) {
	for _, bad := range []string{"http://127.0.0.1:80", "http://example.org:8080", "http://localhost:80", "http://user@router:80", "http://router:0", "http://router:65536", "http://router:80/path", "http://router:80?x", "https://router:80"} {
		if validOrigin(bad) {
			t.Fatal(bad)
		}
	}
	if !validOrigin("http://my-router:8080") {
		t.Fatal("rejected service")
	}
}

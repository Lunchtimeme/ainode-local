package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed web/*
var web embed.FS

func authorized(r *http.Request, key string) bool {
	return key != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) == 1
}
func decode(r io.Reader, dst any) error {
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}
func (m *manager) admin(key string) http.Handler {
	sub, _ := fs.Sub(web, "web")
	static := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; object-src 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			static.ServeHTTP(w, r)
			return
		}
		if !authorized(r, key) {
			problem(w, 401, errors.New("manager key required"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" && r.URL.Path == "/api/status" {
			json.NewEncoder(w).Encode(m.status())
			return
		}
		if r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()
		var err error
		body := http.MaxBytesReader(w, r.Body, 8192)
		switch r.URL.Path {
		case "/api/service":
			var a serviceRequest
			if err = decode(body, &a); err == nil {
				err = m.control(ctx, a)
			}
		case "/api/enroll":
			var a enrollment
			if err = decode(body, &a); err == nil {
				err = m.enroll(ctx, a)
			}
		case "/api/action":
			var a struct{ Action, Name, Model string }
			if err = decode(body, &a); err == nil {
				err = m.action(ctx, a.Action, a.Name, a.Model)
			}
		case "/api/policy":
			raw, readErr := io.ReadAll(body)
			if err = readErr; err == nil {
				if err = m.enter(ctx); err == nil {
					p := m.policy
					if err = decode(bytes.NewReader(raw), &p); err == nil {
						err = m.updatePolicy(p)
					}
					m.leave()
				}
			}
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			problem(w, 409, err)
			return
		}
		io.WriteString(w, `{"ok":true}`)
	})
}
func serve(addr string, h http.Handler) {
	s := http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	log.Fatal(s.ListenAndServe())
}
func setup(dir string) (*manager, string, error) {
	keyFile := filepath.Join(dir, "manager.key")
	info, err := os.Lstat(keyFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, "", errors.New("manager.key must be a private regular file")
	}
	key, err := os.ReadFile(keyFile)
	if err != nil || len(strings.TrimSpace(string(key))) < 32 {
		return nil, "", errors.New("missing or short manager.key")
	}
	var config struct {
		Policy   Policy   `json:"policy"`
		Backends []Config `json:"backends"`
	}
	f, err := os.Open(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	if err = decode(f, &config); err != nil {
		return nil, "", err
	}
	file := filepath.Join(dir, "policy.json")
	if raw, e := os.ReadFile(file); e == nil {
		if err = json.Unmarshal(raw, &config.Policy); err != nil {
			return nil, "", err
		}
	} else if !os.IsNotExist(e) {
		return nil, "", e
	}
	if !config.Policy.valid() || len(config.Backends) == 0 {
		return nil, "", errors.New("invalid policy or empty backend list")
	}
	seen := map[string]bool{}
	var bs []*backend
	for _, c := range config.Backends {
		if seen[c.Name] {
			return nil, "", errors.New("duplicate backend")
		}
		seen[c.Name] = true
		prefix := os.Getenv("AINODE_PREFIX")
		if prefix == "" {
			prefix = "ainode"
		}
		c.URL = strings.ReplaceAll(c.URL, "{prefix}", prefix)
		b, e := newBackend(c)
		if e != nil {
			return nil, "", fmt.Errorf("%s: %w", c.Name, e)
		}
		bs = append(bs, b)
	}
	for _, b := range bs {
		if b.Slots != "" {
			if err := clearOrphans(b.Slots); err != nil {
				return nil, "", err
			}
		}
	}
	m := newManager(bs, config.Policy)
	m.policyFile = file
	m.dir = dir
	if err = m.readEnrollments(); err != nil {
		return nil, "", err
	}
	m.publish()
	return m, strings.TrimSpace(string(key)), nil
}
func main() {
	dir := os.Getenv("MANAGER_DIR")
	if dir == "" {
		dir = "/config"
	}
	m, key, err := setup(dir)
	if err != nil {
		log.Fatal(err)
	}
	bind := os.Getenv("MANAGER_BIND")
	if bind == "" {
		bind = "127.0.0.1"
	}
	if profiles := os.Getenv("MANAGER_PROFILES"); profiles != "" {
		go m.monitorStack(profiles)
	}
	m.sweep()
	go func() {
		for range time.Tick(10 * time.Second) {
			m.sweep()
		}
	}()
	for _, b := range m.backends {
		if ports[b.Name] == 0 {
			continue
		}
		handler := m.ollamaCompat(b, m.gateway(b))
		go serve(fmt.Sprintf("%s:%d", bind, ports[b.Name]), handler)
		if b.Name == "llm" {
			// Old application endpoints are aliases, never separate GPU lanes.
			for _, name := range []string{"ollama", "prism"} {
				present := false
				for _, other := range m.backends {
					if other.Name == name {
						present = true
					}
				}
				if !present {
					go serve(fmt.Sprintf("%s:%d", bind, ports[name]), handler)
				}
			}
		}
	}
	go serve(bind+":19875", http.HandlerFunc(m.routeCustom))
	serve(bind+":8787", m.admin(key))
}

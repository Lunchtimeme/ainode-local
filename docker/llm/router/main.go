package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
)

func (s *supervisor) childProxy(c *child) *httputil.ReverseProxy {
	// Guard even delayed dials: the port may have been reused by another child.
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.current != c || c.unloading {
			conn.Close()
			return nil, net.ErrClosed
		}
		return conn, nil
	}}
	return &httputil.ReverseProxy{
		Transport:     transport,
		Rewrite:       func(r *httputil.ProxyRequest) { r.SetURL(&url.URL{Scheme: "http", Host: s.childAddr()}) },
		FlushInterval: -1,
	}
}

func (s *supervisor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/models", "/v1/models":
		if r.Method != "GET" {
			http.Error(w, "expected GET", 405)
			return
		}
		if r.URL.Path == "/models" && r.URL.Query().Get("reload") == "1" {
			if err := s.reload(); err != nil {
				http.Error(w, err.Error(), 409)
				return
			}
		}
		s.mu.Lock()
		data := make([]map[string]any, 0, len(s.models))
		for _, id := range slices.Sorted(maps.Keys(s.models)) {
			data = append(data, map[string]any{"id": id, "object": "model", "status": map[string]string{"value": s.status[id]}})
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	case "/models/load", "/models/unload":
		if r.Method != "POST" {
			http.Error(w, "expected POST", 405)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		if dec.Decode(&body) != nil || body.Model == "" || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "expected model", 400)
			return
		}
		if code, err := s.change(r.Context(), body.Model, r.URL.Path == "/models/load"); err != nil {
			http.Error(w, err.Error(), code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"success":true}`)
	default:
		s.mu.Lock()
		c := s.current
		if c == nil || c.unloading || s.status[c.id] != "loaded" {
			s.mu.Unlock()
			http.Error(w, "no model ready", 503)
			return
		}
		s.mu.Unlock()
		c.proxy.ServeHTTP(w, r)
	}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	s := &supervisor{ctx: ctx, path: "/registry/models.ini", root: "/opt", port: "8081", timeout: 5 * time.Minute}
	if err := s.reload(); err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Addr: ":8080", Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() { <-ctx.Done(); server.Close() }()
	err := server.ListenAndServe()
	cancel()
	s.shutdown()
	if err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

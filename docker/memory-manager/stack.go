package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Only check known Compose service names, never a URL supplied by a client.
// A listening socket is a reachability indicator, not application health.
func (m *manager) monitorStack(profiles string) {
	enabled := "," + profiles + ","
	services := map[string]string{"reverseproxy": "80"}
	for name, port := range map[string]string{"openwebui": "8080", "chroma": "8000", "kokoro-fastapi": "8880", "searxng": "8080", "crawl4ai": "11235", "hindsight": "8888", "hindsight-decider": "8000"} {
		profile := name
		switch name {
		case "chroma":
			profile = "openwebui"
		case "kokoro-fastapi":
			profile = "kokoro"
		}
		if strings.Contains(enabled, ","+profile+",") {
			services[name] = port
		}
	}
	for {
		reachable := make(map[string]bool, len(services))
		for name, port := range services {
			conn, err := net.DialTimeout("tcp", net.JoinHostPort(name, port), time.Second)
			reachable[name] = err == nil
			if err == nil {
				conn.Close()
			}
		}
		m.services.Store(reachable)
		select {
		case <-time.After(30 * time.Second):
		case <-m.recheck:
		}
	}
}

type serviceRequest struct {
	Name   string `json:"name"`
	Action string `json:"action"`
}

func (m *manager) hasControl() bool {
	info, err := os.Lstat(filepath.Join(m.dir, "control.sock"))
	return m.dir != "" && err == nil && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm()&0077 == 0
}
func (m *manager) control(ctx context.Context, a serviceRequest) error {
	services, _ := m.services.Load().(map[string]bool)
	if _, ok := services[a.Name]; !ok || (a.Action != "start" && a.Action != "stop") {
		return errors.New("unknown stack service or action")
	}
	failed := errors.New("service operation failed; check the AINode host helper and container")
	if !m.hasControl() {
		return failed
	}
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(m.dir, "control.sock"))
	if err != nil {
		return failed
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(150 * time.Second))
	var reply struct{ OK bool }
	if json.NewEncoder(c).Encode(a) != nil || json.NewDecoder(c).Decode(&reply) != nil || !reply.OK {
		return failed
	}
	select {
	case m.recheck <- struct{}{}:
	default:
	}
	return nil
}

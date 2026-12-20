package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"reflect"
	"sync"
	"time"
)

func (s *supervisor) childAddr() string { return "127.0.0.1:" + s.port }

type child struct {
	id        string
	cmd       *exec.Cmd
	done      chan struct{}
	proxy     *httputil.ReverseProxy
	unloading bool
}

type supervisor struct {
	ctx              context.Context
	path, root, port string
	timeout          time.Duration
	lifecycle        sync.Mutex // serialize start, stop and shutdown through Wait
	mu               sync.Mutex // status remains readable during startup
	models           map[string]preset
	status           map[string]string
	current          *child
}

func (s *supervisor) reload() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := readRegistry(s.path)
	if err != nil {
		return err
	}
	if s.current != nil {
		for id, p := range s.models {
			if !reflect.DeepEqual(next[id], p) {
				return fmt.Errorf("only additions allowed while a model is resident")
			}
		}
	}
	status := make(map[string]string, len(next))
	for id, p := range next {
		status[id] = "unloaded"
		if reflect.DeepEqual(s.models[id], p) {
			status[id] = s.status[id]
		}
	}
	s.models, s.status = next, status
	return nil
}

func (s *supervisor) command(id string, p preset) *exec.Cmd {
	dir := s.root + "/" + p.runtime
	args := []string{"--host", "127.0.0.1", "--port", s.port, "--no-webui", "--alias", id}
	cmd := exec.Command(dir+"/llama-server", append(args, p.args...)...)
	lib := dir
	if old := os.Getenv("LD_LIBRARY_PATH"); old != "" {
		lib += ":" + old
	}
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+lib)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd
}

func (s *supervisor) reap(c *child) {
	c.cmd.Wait()
	s.mu.Lock()
	s.status[c.id] = "failed"
	if c.unloading {
		s.status[c.id] = "unloaded"
	}
	s.current = nil
	close(c.done)
	s.mu.Unlock()
}

func (s *supervisor) stop(c *child) {
	if c == nil {
		return
	}
	c.cmd.Process.Kill()
	<-c.done
}

func (s *supervisor) shutdown() {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.mu.Lock()
	c := s.current
	s.mu.Unlock()
	s.stop(c)
}

func (s *supervisor) change(ctx context.Context, id string, load bool) (int, error) {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.mu.Lock()
	if s.ctx.Err() != nil || ctx.Err() != nil {
		s.mu.Unlock()
		return 503, fmt.Errorf("operation canceled")
	}
	p, ok := s.models[id]
	if !ok {
		s.mu.Unlock()
		return 404, fmt.Errorf("unknown model")
	}
	c := s.current
	if c != nil && c.id != id {
		s.mu.Unlock()
		return 409, fmt.Errorf("different model resident")
	}
	if !load {
		if c == nil {
			s.status[id] = "unloaded"
		} else {
			c.unloading = true
		}
		s.mu.Unlock()
		s.stop(c)
		return 200, nil
	}
	if c != nil {
		ready := s.status[id] == "loaded"
		s.mu.Unlock()
		if !ready {
			return 503, fmt.Errorf("child exiting")
		}
		return 200, nil
	}
	c = &child{id: id, cmd: s.command(id, p), done: make(chan struct{})}
	if err := c.cmd.Start(); err != nil {
		s.status[id] = "failed"
		s.mu.Unlock()
		return 502, fmt.Errorf("cannot start %s runtime", p.runtime)
	}
	c.proxy = s.childProxy(c)
	s.current = c
	s.status[id] = "loading"
	s.mu.Unlock()
	go s.reap(c)
	if err := s.waitReady(ctx, c); err != nil {
		s.stop(c)
		return 502, err
	}
	return 200, nil
}

func (s *supervisor) waitReady(parent context.Context, c *child) error {
	ctx, cancel := context.WithTimeout(parent, s.timeout)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	client := http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-c.done:
			return fmt.Errorf("child exited before ready")
		case <-ctx.Done():
			return fmt.Errorf("waiting for health: %w", ctx.Err())
		case <-tick.C:
			req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+s.childAddr()+"/health", nil)
			res, err := client.Do(req)
			if err != nil {
				continue
			}
			res.Body.Close()
			if res.StatusCode == 200 {
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.current != c || s.status[c.id] != "loading" || ctx.Err() != nil {
					return fmt.Errorf("startup interrupted")
				}
				s.status[c.id] = "loaded"
				return nil
			}
		}
	}
}

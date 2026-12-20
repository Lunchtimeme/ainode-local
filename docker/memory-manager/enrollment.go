package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func (b *backend) engine() string {
	if ports[b.Name] == 0 {
		return "llm"
	} // separate llama.cpp router, same control protocol
	return b.Name
}
func (b *backend) connection() (string, string, string) {
	if ports[b.Name] == 0 {
		return os.Getenv("ENDPOINT_ROUTERS") + "/" + b.Name + "/v1", "", "llama.cpp · separate router"
	}
	endpoint := os.Getenv("ENDPOINT_" + strings.ToUpper(b.Name))
	native := ""
	if b.Name == "ollama" || b.Name == "llm" {
		native = strings.TrimSuffix(endpoint, "/v1")
	}
	llm := os.Getenv("AINODE_LLM_BACKEND")
	runtime := map[string]string{"ollama": "Ollama · " + llm, "prism": "Prism llama.cpp · " + llm, "llm": "Local LLM · " + llm, "strata": "Strata · requires Strata API key", "comfyui": "ComfyUI · HTTP Basic authentication"}
	return endpoint, native, runtime[b.Name]
}

// Only dial other containers on the inference bridge. Resolve and dial the
// same numeric IP on every new connection, not just during enrollment.
var routerTransport = &http.Transport{IdleConnTimeout: 90 * time.Second, DialContext: dialRouter}

func dialRouter(ctx context.Context, network, addr string) (net.Conn, error) {
	denied := errors.New("router must be a peer on the inference bridge")
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, denied
	}
	local, err := net.DefaultResolver.LookupIP(ctx, "ip4", "manager-inference")
	if err != nil || len(local) != 1 {
		return nil, denied
	}
	peers, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil || len(peers) != 1 {
		return nil, denied
	}
	ip := peers[0]
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		subnet, ok := a.(*net.IPNet)
		if !ok || !subnet.IP.Equal(local[0]) || !subnet.Contains(ip) || ip.Equal(local[0]) {
			continue
		}
		gateway := subnet.IP.Mask(subnet.Mask)
		gateway[len(gateway)-1]++
		if ip.Equal(gateway) {
			return nil, denied
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
	}
	return nil, denied
}
func (m *manager) routeCustom(w http.ResponseWriter, r *http.Request) {
	name, _, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	h, found := m.routers.Load(name)
	if !ok || !found {
		http.NotFound(w, r)
		return
	}
	http.StripPrefix("/"+name, h.(http.Handler)).ServeHTTP(w, r)
}

type enrollment struct {
	Name      string `json:"name"`
	Model     string `json:"model"`
	Peak      int    `json:"peak_mib"`
	URL       string `json:"url,omitempty"`
	Modelfile string `json:"modelfile,omitempty"`
}

var slug = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validOrigin(origin string) bool {
	host, p, err := net.SplitHostPort(strings.TrimPrefix(origin, "http://"))
	port, e := strconv.Atoi(p)
	return strings.HasPrefix(origin, "http://") && err == nil && slug.MatchString(host) && host != "localhost" && e == nil && port > 0 && port <= 65535 && strconv.Itoa(port) == p
}
func (m *manager) enroll(ctx context.Context, a enrollment) error {
	if err := m.enter(ctx); err != nil {
		return err
	}
	defer m.leave()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return m.register(ctx, a, true)
}
func (m *manager) readEnrollments() error {
	data, err := os.ReadFile(filepath.Join(m.dir, "enrollments.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []enrollment
	if err = json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, a := range list {
		if err = m.register(context.Background(), a, false); err != nil {
			return err
		}
	}
	return nil
}
func (m *manager) register(ctx context.Context, a enrollment, save bool) (result error) {
	if a.Name == "llm" && strings.HasSuffix(a.Model, ":latest") {
		return errors.New("omit the implicit :latest suffix")
	}
	if !slug.MatchString(a.Name) || a.Peak < 1 || a.Peak > 1<<24 || len(a.Model) > 512 || strings.TrimSpace(a.Model) == "" || strings.ContainsAny(a.Model, "\r\n\x00") {
		return errors.New("invalid router, model ID or VRAM budget")
	}
	var b *backend
	for _, v := range m.backends {
		if v.Name == a.Name {
			b = v
		}
		if a.URL != "" && v.URL == a.URL {
			return errors.New("router already managed; select it from the list")
		}
	}
	fresh := b == nil
	if fresh {
		if ports[a.Name] != 0 || !validOrigin(a.URL) {
			return errors.New("expected a new llama.cpp router at http://docker-service:port")
		}
		b = &backend{Config: Config{Name: a.Name, URL: a.URL, Model: a.Model}, state: "unknown"}
	} else if !b.multi() || a.URL != "" {
		return errors.New("select an existing multi-model router without a URL")
	} else if sameModel(b, b.Model, a.Model) || b.Peaks[a.Model] != 0 {
		return errors.New("model already enrolled")
	}
	if save && a.Modelfile != "" {
		if fresh || b.Name != "llm" {
			return errors.New("Modelfile requires the existing llm router")
		}
		section, err := compileModelfile(a.Model, a.Modelfile)
		if err != nil {
			return err
		}
		undo, err := appendRegistry(a.Model, section)
		if err != nil {
			return err
		}
		defer func() {
			if result != nil {
				result = errors.Join(result, undo())
				// The original request may have timed out or disconnected.
				retry, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				result = errors.Join(result, b.reloadRegistry(retry))
			}
		}()
		if err := b.reloadRegistry(ctx); err != nil {
			return err
		}
	}
	a.Modelfile = "" // The registry owns the preset; never replay it on startup.
	if save {
		if err := b.installed(ctx, a.Model); err != nil {
			return err
		}
		list := append(m.enrolled, a)
		raw, err := json.MarshalIndent(list, "", "  ")
		if err != nil {
			return err
		}
		file := filepath.Join(m.dir, "enrollments.json")
		tmp := file + ".tmp"
		if err = os.WriteFile(tmp, raw, 0600); err != nil {
			return err
		}
		if err = os.Rename(tmp, file); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	if b.Peaks == nil {
		b.Peaks = map[string]int{}
	}
	b.Peaks[a.Model] = a.Peak
	if fresh {
		m.backends = append(m.backends, b)
		m.routers.Store(b.Name, m.gateway(b))
	}
	m.enrolled = append(m.enrolled, a)
	return nil
}
func (b *backend) installed(ctx context.Context, id string) error {
	if b.Name == "ollama" {
		var x struct{ Models []struct{ Name string } }
		if err := b.call(ctx, "/api/tags", nil, &x); err != nil {
			return err
		}
		for _, v := range x.Models {
			if sameModel(b, v.Name, id) {
				return nil
			}
		}
	} else {
		var x struct {
			Data []struct {
				ID     string
				Status struct{ Value string }
			}
		}
		if err := b.call(ctx, "/v1/models", nil, &x); err != nil {
			return err
		}
		for _, v := range x.Data {
			if v.ID == id && v.Status.Value != "" {
				return nil
			}
		}
	}
	return errors.New("model not advertised by this router; check the installed ID and router mode")
}

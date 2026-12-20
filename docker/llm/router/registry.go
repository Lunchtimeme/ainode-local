package main

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"strings"
)

type preset struct {
	runtime string
	args    []string
}

var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func (p *preset) add(key, value string) bool {
	if value == "" || strings.ContainsRune(value, 0) || strings.HasPrefix(value, "--") {
		return false
	}
	switch key {
	case "runtime":
		p.runtime = value
		return true
	case "embedding", "jinja", "no-mmproj-offload", "no-mmproj", "spec-draft-backend-sampling":
		switch strings.ToLower(value) {
		case "true", "on", "1":
		case "false", "off", "0":
			if key != "jinja" && key != "spec-draft-backend-sampling" {
				return true
			}
			key = "no-" + key
		default:
			return false
		}
		p.args = append(p.args, "--"+key)
		return true
	case "flash-attn", "fit":
		switch strings.ToLower(value) {
		case "true", "on", "1":
			value = "on"
		case "false", "off", "0":
			value = "off"
		case "auto":
			if key != "flash-attn" {
				return false
			}
			value = "auto"
		default:
			return false
		}
	case "model", "mmproj", "lora-scaled", "chat-template-file", "slot-save-path",
		"ctx-size", "n-gpu-layers", "parallel", "threads", "batch-size", "ubatch-size",
		"cache-ram", "cache-type-k", "cache-type-v", "pooling", "predict", "n-predict",
		"temp", "top-k", "top-p", "min-p", "repeat-penalty", "repeat-last-n", "seed",
		"presence-penalty", "spec-type", "spec-draft-n-max", "spec-draft-p-min":
	default:
		return false
	}
	p.args = append(p.args, "--"+key, value)
	return true
}

func readRegistry(path string) (map[string]preset, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fallback := os.Getenv("AINODE_LLM_RUNTIME")
	if os.Getenv("AINODE_LLM_BACKEND") == "rocm" {
		fallback = "prism"
	} else if fallback == "" {
		fallback = "llamacpp"
	}
	models := map[string]preset{}
	var id string
	var p preset
	var seen map[string]bool
	finish := func() error {
		if id != "" {
			if !seen["model"] || (p.runtime != "prism" && p.runtime != "llamacpp") {
				return fmt.Errorf("%s: missing model or invalid runtime", id)
			}
			models[id] = p
		}
		return nil
	}
	version := false
	s := bufio.NewScanner(f)
	for n := 1; s.Scan(); n++ {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if version && strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			if err := finish(); err != nil {
				return nil, err
			}
			id = strings.TrimSpace(line[1 : len(line)-1])
			if _, exists := models[id]; exists || !modelID.MatchString(id) || strings.HasSuffix(id, ":latest") {
				return nil, fmt.Errorf("line %d: duplicate or invalid model ID", n)
			}
			p = preset{runtime: fallback}
			seen = map[string]bool{}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !version && k == "version" && v == "1" {
			version = true
			continue
		}
		if k == "n-predict" {
			k = "predict"
		}
		if !ok || id == "" || seen[k] || !p.add(k, v) {
			return nil, fmt.Errorf("line %d: unsupported, duplicate or invalid setting", n)
		}
		seen[k] = true
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	if !version {
		return nil, fmt.Errorf("expected version = 1")
	}
	if err := finish(); err != nil {
		return nil, err
	}
	return models, nil
}

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// Keep the dashboard subset in sync with scripts/llm-modelfile.py. A paste
// has no trusted source directory, so only absolute container paths work.
var (
	presetID   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	modelPath  = regexp.MustCompile(`^/models/([A-Za-z0-9._@+-]+/)*[A-Za-z0-9._@+-]+\.(?i:gguf)$`)
	blobPath   = regexp.MustCompile(`^/blobs/sha256-[a-fA-F0-9]{1,128}$`)
	decimal    = regexp.MustCompile(`^-?([0-9]{1,20}(\.[0-9]{0,20})?|\.[0-9]{1,20})([eE][+-]?[0-9]{1,3})?$`)
	parameters = map[string]string{
		"num_ctx": "ctx-size", "num_gpu": "n-gpu-layers", "temperature": "temp",
		"top_p": "top-p", "top_k": "top-k", "repeat_penalty": "repeat-penalty",
		"min_p": "min-p", "num_predict": "n-predict", "num_thread": "threads",
		"seed": "seed", "repeat_last_n": "repeat-last-n",
	}
)

func checkGGUF(path string) error {
	if len(path) > 1024 || filepath.Clean(path) != path || (!modelPath.MatchString(path) && !blobPath.MatchString(path)) {
		return errors.New("expected /models/...gguf or /blobs/sha256-<hex>")
	}
	// Walk by descriptor, refusing symlinks even in intermediate directories.
	fd := -1
	for part := range strings.SplitSeq(path[1:], "/") {
		var next int
		var err error
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_CLOEXEC
		if fd < 0 {
			next, err = syscall.Open("/"+part, flags|syscall.O_DIRECTORY, 0)
		} else {
			next, err = syscall.Openat(fd, part, flags, 0)
			syscall.Close(fd)
		}
		if err != nil {
			return fmt.Errorf("cannot open mounted GGUF: %w", err)
		}
		fd = next
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	return validateGGUF(f)
}

func validateGGUF(f *os.File) error {
	info, err := f.Stat()
	var fs syscall.Statfs_t
	const stReadonly = 1 // Linux ST_RDONLY
	if err != nil || !info.Mode().IsRegular() || syscall.Fstatfs(int(f.Fd()), &fs) != nil || fs.Flags&stReadonly == 0 {
		return errors.New("expected a regular file on a read-only mount")
	}
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil || string(magic[:]) != "GGUF" {
		return errors.New("missing GGUF header")
	}
	return nil
}

func presetValue(key, value string) (string, error) {
	lower := strings.ToLower(value)
	var allowed string
	switch key {
	case "runtime":
		allowed = "llamacpp prism"
	case "mmproj":
		return value, checkGGUF(value)
	case "no-mmproj-offload", "no-mmproj", "embedding":
		allowed = "true false"
	case "fit":
		allowed = "on off true false"
	case "flash-attn":
		allowed = "on off true false auto"
	case "pooling":
		allowed = "none mean cls last rank"
	case "cache-type-k", "cache-type-v":
		allowed = "f32 f16 bf16 q8_0 q4_0 q4_1 q5_0 q5_1 iq4_nl"
	case "temp", "top-p", "min-p", "repeat-penalty":
		n, err := strconv.ParseFloat(value, 64)
		if err == nil && decimal.MatchString(value) && n >= 0 && (key != "repeat-penalty" || n > 0) && (key != "top-p" && key != "min-p" || n <= 1) {
			return value, nil
		}
	case "ctx-size", "threads", "batch-size", "ubatch-size", "top-k", "n-gpu-layers", "n-predict", "repeat-last-n", "seed":
		n, err := strconv.ParseInt(value, 10, 32)
		if err == nil && !strings.HasPrefix(value, "+") {
			switch key {
			case "seed":
				return value, nil
			case "n-gpu-layers", "n-predict", "repeat-last-n":
				if n >= -1 {
					return value, nil
				}
			case "top-k":
				if n >= 0 {
					return value, nil
				}
			default:
				if n > 0 {
					return value, nil
				}
			}
		}
	default:
		return "", errors.New("unsupported or managed setting")
	}
	for option := range strings.FieldsSeq(allowed) {
		if option == lower {
			return lower, nil
		}
	}
	return "", fmt.Errorf("invalid value for %s", key)
}

func compileModelfile(id, text string) (string, error) {
	if strings.HasSuffix(id, ":latest") || !presetID.MatchString(id) {
		return "", errors.New("new model ID must start with a letter or digit and use only letters, digits, dot, dash or underscore (max 128)")
	}
	if strings.ContainsRune(text, 0) {
		return "", errors.New("NUL in Modelfile")
	}
	var model string
	var settings strings.Builder
	seen := map[string]bool{}
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		var key, value string
		switch {
		case strings.HasPrefix(line, "#"):
			comment := strings.TrimSpace(line[1:])
			prefix, rest, ok := strings.Cut(comment, ":")
			if !ok || !strings.EqualFold(prefix, "ainode") {
				continue
			}
			key, value, ok = strings.Cut(rest, "=")
			if !ok {
				return "", fmt.Errorf("line %d: expected # ainode: key = value", i+1)
			}
			key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		case strings.EqualFold(fields[0], "FROM") && len(fields) == 2 && model == "":
			model = fields[1]
			if err := checkGGUF(model); err != nil {
				return "", fmt.Errorf("line %d: FROM: %w", i+1, err)
			}
			continue
		case strings.EqualFold(fields[0], "PARAMETER") && len(fields) == 3:
			key, value = parameters[fields[1]], fields[2]
		default:
			return "", fmt.Errorf("line %d: expected one FROM path or a supported PARAMETER", i+1)
		}
		if seen[key] {
			return "", fmt.Errorf("line %d: duplicate %s", i+1, key)
		}
		value, err := presetValue(key, value)
		if err != nil {
			return "", fmt.Errorf("line %d: %w", i+1, err)
		}
		seen[key] = true
		fmt.Fprintf(&settings, "%s = %s\n", key, value)
	}
	if model == "" {
		return "", errors.New("missing FROM path")
	}
	return fmt.Sprintf("\n[%s]\nmodel = %s\n%sparallel = 1\ncache-ram = 0\nslot-save-path = /slots/llm\n", id, model, settings.String()), nil
}

func (b *backend) reloadRegistry(ctx context.Context) error {
	return b.call(ctx, "/models?reload=1", nil, nil)
}

func replaceRegistry(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".models-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// The manager lane serializes enrollment through reload, verification and save.
func appendRegistry(id, section string) (func() error, error) {
	dir := os.Getenv("LLM_REGISTRY_DIR")
	if dir == "" {
		dir = "/registry"
	}
	path := filepath.Join(dir, "models.ini")
	info, err := os.Lstat(path)
	missing := os.IsNotExist(err)
	mode := os.FileMode(0644)
	var old []byte
	if !missing {
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("models.ini must be a regular file")
		}
		mode = info.Mode().Perm()
		old, err = os.ReadFile(path)
		if err != nil {
			return nil, err
		}
	}
	for line := range strings.SplitSeq(string(old), "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "["); ok {
			name, _, _ = strings.Cut(name, "]")
			if strings.TrimSpace(name) == id {
				return nil, errors.New("model ID already in models.ini")
			}
		}
	}
	base := string(old)
	if strings.TrimSpace(base) == "" {
		base = "version = 1\n"
	} else if !strings.HasSuffix(base, "\n") {
		base += "\n"
	}
	updated := []byte(base + section)
	if err := replaceRegistry(path, updated, mode); err != nil {
		return nil, err
	}
	return func() error {
		current, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, updated) {
			return errors.New("models.ini changed externally; cannot roll back safely")
		}
		if missing {
			return os.Remove(path)
		}
		return replaceRegistry(path, old, mode)
	}, nil
}

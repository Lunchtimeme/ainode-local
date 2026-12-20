package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Memory holds the GPU VRAM totals and host free RAM, all in MiB.
type Memory struct {
	Total   int
	Used    int
	RAMFree int
}

// Package-level hooks keep filesystem and command access injectable for tests.
var (
	telemetryDRMRoot     = "/sys/class/drm"
	telemetryMeminfoPath = "/proc/meminfo"
	telemetryGetenv      = os.Getenv
	telemetryLookPath    = exec.LookPath
	telemetryRunCommand  = func(name string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, name, args...).Output()
	}
)

func readMemory() (Memory, error) {
	ramFree, err := readMemAvailableMiB(telemetryMeminfoPath)
	if err != nil {
		return Memory{}, err
	}

	requestedCard := telemetryGetenv("AINODE_GPU_CARD")
	var total, used int

	if telemetryGetenv("AINODE_LLM_BACKEND") == "cuda" {
		if requestedCard != "" {
			return Memory{}, fmt.Errorf("AINODE_GPU_CARD selects an AMD card and cannot be used with CUDA")
		}
		total, used, err = readNVIDIAVRAM()
		if err != nil {
			return Memory{}, err
		}
	} else if requestedCard != "" {
		if !isDRMCardName(requestedCard) {
			return Memory{}, fmt.Errorf("invalid AINODE_GPU_CARD %q", requestedCard)
		}
		total, used, err = readAMDVRAM(telemetryDRMRoot, requestedCard)
		if err != nil {
			return Memory{}, err
		}
	} else {
		cards, err := findAMDCards(telemetryDRMRoot)
		if err != nil {
			return Memory{}, err
		}
		switch len(cards) {
		case 0:
			total, used, err = readNVIDIAVRAM()
			if err != nil {
				return Memory{}, fmt.Errorf("no AMD GPU found: %w", err)
			}
		case 1:
			total, used, err = readAMDVRAM(telemetryDRMRoot, cards[0])
			if err != nil {
				return Memory{}, err
			}
		default:
			return Memory{}, fmt.Errorf("ambiguous GPU selection: multiple AMD cards found: %s", strings.Join(cards, ", "))
		}
	}

	return Memory{Total: total, Used: used, RAMFree: ramFree}, nil
}

func readMemAvailableMiB(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}

	var availableKB uint64
	found := false
	for _, line := range strings.Split(string(data), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(key) != "MemAvailable" {
			continue
		}
		if found {
			return 0, fmt.Errorf("duplicate MemAvailable in %s", path)
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, fmt.Errorf("invalid MemAvailable line in %s", path)
		}
		value, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid MemAvailable value %q in %s", fields[0], path)
		}
		availableKB = value
		found = true
	}
	if !found {
		return 0, fmt.Errorf("MemAvailable not found in %s", path)
	}

	ramFree, err := telemetryMiB(availableKB, 1024)
	if err != nil {
		return 0, fmt.Errorf("invalid MemAvailable in %s: %w", path, err)
	}
	return ramFree, nil
}

func readAMDVRAM(root, card string) (int, int, error) {
	deviceDir := filepath.Join(root, card, "device")
	totalBytes, err := readUintFile(filepath.Join(deviceDir, "mem_info_vram_total"))
	if err != nil {
		return 0, 0, err
	}
	usedBytes, err := readUintFile(filepath.Join(deviceDir, "mem_info_vram_used"))
	if err != nil {
		return 0, 0, err
	}
	if totalBytes == 0 {
		return 0, 0, fmt.Errorf("invalid VRAM total 0 for %s", card)
	}
	if usedBytes > totalBytes {
		return 0, 0, fmt.Errorf("invalid VRAM values for %s: used %d exceeds total %d", card, usedBytes, totalBytes)
	}

	total, err := telemetryMiB(totalBytes, 1024*1024)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid VRAM total for %s: %w", card, err)
	}
	used, err := telemetryMiB(usedBytes, 1024*1024)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid VRAM used for %s: %w", card, err)
	}
	return total, used, nil
}

func readUintFile(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return 0, fmt.Errorf("empty value in %s", path)
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q in %s", value, path)
	}
	return n, nil
}

func findAMDCards(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", root, err)
	}

	var cards []string
	for _, entry := range entries {
		name := entry.Name()
		if !isDRMCardName(name) {
			continue
		}
		usable, err := hasAMDMemInfo(filepath.Join(root, name, "device"))
		if err != nil {
			return nil, err
		}
		if usable {
			cards = append(cards, name)
		}
	}
	return cards, nil
}

func hasAMDMemInfo(deviceDir string) (bool, error) {
	found := false
	for _, name := range []string{"mem_info_vram_total", "mem_info_vram_used"} {
		path := filepath.Join(deviceDir, name)
		if _, err := os.Stat(path); err == nil {
			found = true
		} else if !os.IsNotExist(err) {
			return false, fmt.Errorf("stat %s: %w", path, err)
		}
	}
	return found, nil
}

func isDRMCardName(name string) bool {
	const prefix = "card"
	if !strings.HasPrefix(name, prefix) || len(name) == len(prefix) {
		return false
	}
	for i := len(prefix); i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

func readNVIDIAVRAM() (int, int, error) {
	path, err := telemetryLookPath("nvidia-smi")
	if err != nil {
		return 0, 0, fmt.Errorf("nvidia-smi not found")
	}
	out, err := telemetryRunCommand(path,
		"--query-gpu=memory.total,memory.used",
		"--format=csv,noheader,nounits",
	)
	if err != nil {
		return 0, 0, fmt.Errorf("run nvidia-smi: %w", err)
	}
	return parseNVIDIAOutput(out)
}

func parseNVIDIAOutput(out []byte) (int, int, error) {
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return 0, 0, fmt.Errorf("nvidia-smi returned no GPU data")
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) != 1 {
		return 0, 0, fmt.Errorf("ambiguous NVIDIA GPU data: expected one GPU, got %d lines", len(lines))
	}
	fields := strings.Split(lines[0], ",")
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("invalid nvidia-smi output %q", lines[0])
	}
	total, err := parseNVIDIAMiB(fields[0])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid nvidia-smi total in %q: %w", lines[0], err)
	}
	used, err := parseNVIDIAMiB(fields[1])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid nvidia-smi used in %q: %w", lines[0], err)
	}
	if total == 0 {
		return 0, 0, fmt.Errorf("invalid nvidia-smi total 0 in %q", lines[0])
	}
	if used > total {
		return 0, 0, fmt.Errorf("invalid nvidia-smi values in %q: used exceeds total", lines[0])
	}
	return total, used, nil
}

func parseNVIDIAMiB(field string) (int, error) {
	value := strings.TrimSpace(field)
	if value == "" {
		return 0, fmt.Errorf("empty value")
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", value)
	}
	if n > uint64(^uint(0)>>1) {
		return 0, fmt.Errorf("number %q out of range", value)
	}
	return int(n), nil
}

func telemetryMiB(value, unit uint64) (int, error) {
	mib := value / unit
	if mib > uint64(^uint(0)>>1) {
		return 0, fmt.Errorf("value %d out of range", value)
	}
	return int(mib), nil
}

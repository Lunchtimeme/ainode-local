package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type telemetryFixture struct {
	drmRoot string
	meminfo string
	baseDir string
}

func setupTelemetryFixture(t *testing.T) *telemetryFixture {
	t.Helper()
	t.Setenv("AINODE_GPU_CARD", "")
	t.Setenv("AINODE_LLM_BACKEND", "")

	baseDir := t.TempDir()
	fx := &telemetryFixture{
		baseDir: baseDir,
		drmRoot: filepath.Join(baseDir, "drm"),
		meminfo: filepath.Join(baseDir, "meminfo"),
	}
	if err := os.MkdirAll(fx.drmRoot, 0o755); err != nil {
		t.Fatalf("mkdir drm root: %v", err)
	}
	writeTelemetryFile(t, fx.meminfo, "MemTotal: 67108864 kB\nMemAvailable: 4194304 kB\n")

	oldDRM := telemetryDRMRoot
	oldMeminfo := telemetryMeminfoPath
	oldGetenv := telemetryGetenv
	oldLookPath := telemetryLookPath
	oldRun := telemetryRunCommand
	telemetryDRMRoot = fx.drmRoot
	telemetryMeminfoPath = fx.meminfo
	telemetryGetenv = os.Getenv
	telemetryLookPath = func(string) (string, error) {
		return "", os.ErrNotExist
	}
	telemetryRunCommand = func(string, ...string) ([]byte, error) {
		t.Fatalf("unexpected nvidia-smi invocation")
		return nil, nil
	}
	t.Cleanup(func() {
		telemetryDRMRoot = oldDRM
		telemetryMeminfoPath = oldMeminfo
		telemetryGetenv = oldGetenv
		telemetryLookPath = oldLookPath
		telemetryRunCommand = oldRun
	})
	return fx
}

func writeTelemetryFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func addTelemetryCard(t *testing.T, drmRoot, card, totalBytes, usedBytes string) {
	t.Helper()
	deviceDir := filepath.Join(drmRoot, card, "device")
	writeTelemetryFile(t, filepath.Join(deviceDir, "mem_info_vram_total"), totalBytes)
	writeTelemetryFile(t, filepath.Join(deviceDir, "mem_info_vram_used"), usedBytes)
}

func TestReadMemoryExplicitAMDCard(t *testing.T) {
	fx := setupTelemetryFixture(t)
	addTelemetryCard(t, fx.drmRoot, "card1", "8589934592\n", "1610612736\n")
	addTelemetryCard(t, fx.drmRoot, "card2", "17179869184\n", "0\n")
	t.Setenv("AINODE_GPU_CARD", "card1")

	got, err := readMemory()
	if err != nil {
		t.Fatalf("readMemory() error = %v", err)
	}
	want := Memory{Total: 8192, Used: 1536, RAMFree: 4096}
	if got != want {
		t.Fatalf("readMemory() = %+v, want %+v", got, want)
	}
}

func TestReadMemoryExplicitAMDCardTruncatesMiB(t *testing.T) {
	fx := setupTelemetryFixture(t)
	addTelemetryCard(t, fx.drmRoot, "card0", "1572864\n", "1048576\n")
	writeTelemetryFile(t, fx.meminfo, "MemAvailable: 2047 kB\n")
	t.Setenv("AINODE_GPU_CARD", "card0")

	got, err := readMemory()
	if err != nil {
		t.Fatalf("readMemory() error = %v", err)
	}
	want := Memory{Total: 1, Used: 1, RAMFree: 1}
	if got != want {
		t.Fatalf("readMemory() = %+v, want %+v", got, want)
	}
}

func TestReadMemoryAutoSingleAMDCard(t *testing.T) {
	fx := setupTelemetryFixture(t)
	if err := os.MkdirAll(filepath.Join(fx.drmRoot, "card0", "device"), 0o755); err != nil {
		t.Fatalf("mkdir card0: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(fx.drmRoot, "card1-DP-1"), 0o755); err != nil {
		t.Fatalf("mkdir connector: %v", err)
	}
	addTelemetryCard(t, fx.drmRoot, "card1", "25769803776\n", "2147483648\n")

	got, err := readMemory()
	if err != nil {
		t.Fatalf("readMemory() error = %v", err)
	}
	want := Memory{Total: 24576, Used: 2048, RAMFree: 4096}
	if got != want {
		t.Fatalf("readMemory() = %+v, want %+v", got, want)
	}
}

func TestReadMemoryAutoAmbiguousAMDCards(t *testing.T) {
	fx := setupTelemetryFixture(t)
	addTelemetryCard(t, fx.drmRoot, "card1", "8589934592\n", "1073741824\n")
	addTelemetryCard(t, fx.drmRoot, "card2", "8589934592\n", "1073741824\n")

	_, err := readMemory()
	if err == nil {
		t.Fatal("readMemory() expected ambiguity error, got nil")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("readMemory() error = %v, want ambiguity error", err)
	}
}

func TestReadMemoryExplicitCardMissing(t *testing.T) {
	fx := setupTelemetryFixture(t)
	addTelemetryCard(t, fx.drmRoot, "card1", "8589934592\n", "1073741824\n")
	t.Setenv("AINODE_GPU_CARD", "card2")

	if _, err := readMemory(); err == nil {
		t.Fatal("readMemory() expected missing card error, got nil")
	}
}

func TestReadMemoryInvalidCardName(t *testing.T) {
	valid := []string{"card1", "card0", "card12"}
	invalid := []string{"card", "cardX", "../card1", "card1/..", "card1 ", "gpu1", "renderD128", "card1-device"}

	for _, name := range valid {
		if !isDRMCardName(name) {
			t.Errorf("isDRMCardName(%q) = false, want true", name)
		}
	}
	for _, name := range invalid {
		if isDRMCardName(name) {
			t.Errorf("isDRMCardName(%q) = true, want false", name)
		}
	}

	fx := setupTelemetryFixture(t)
	addTelemetryCard(t, fx.drmRoot, "card1", "8589934592\n", "1073741824\n")
	for _, name := range invalid {
		t.Setenv("AINODE_GPU_CARD", name)
		if _, err := readMemory(); err == nil {
			t.Errorf("readMemory() with AINODE_GPU_CARD=%q expected error, got nil", name)
		}
	}
}

func TestReadMemoryInvalidAMDValues(t *testing.T) {
	cases := []struct {
		name  string
		total string
		used  string
		omit  string
	}{
		{name: "zero total", total: "0\n", used: "0\n"},
		{name: "non numeric total", total: "not-a-number\n", used: "1024\n"},
		{name: "negative used", total: "8589934592\n", used: "-1\n"},
		{name: "overflow total", total: "18446744073709551616\n", used: "1\n"},
		{name: "empty total", total: "\n", used: "1\n"},
		{name: "used exceeds total", total: "1048576\n", used: "2097152\n"},
		{name: "extra token", total: "1048576 extra\n", used: "1\n"},
		{name: "missing total", used: "1\n", omit: "total"},
		{name: "missing used", total: "1048576\n", omit: "used"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupTelemetryFixture(t)
			deviceDir := filepath.Join(fx.drmRoot, "card1", "device")
			if tc.omit != "total" {
				writeTelemetryFile(t, filepath.Join(deviceDir, "mem_info_vram_total"), tc.total)
			}
			if tc.omit != "used" {
				writeTelemetryFile(t, filepath.Join(deviceDir, "mem_info_vram_used"), tc.used)
			}
			t.Setenv("AINODE_GPU_CARD", "card1")

			if _, err := readMemory(); err == nil {
				t.Fatal("readMemory() expected error, got nil")
			}
		})
	}
}

func TestReadMemoryRAMAvailableErrors(t *testing.T) {
	cases := []struct {
		name    string
		meminfo string
	}{
		{name: "missing MemAvailable", meminfo: "MemTotal: 67108864 kB\n"},
		{name: "non numeric", meminfo: "MemAvailable: nope kB\n"},
		{name: "negative", meminfo: "MemAvailable: -1 kB\n"},
		{name: "wrong unit", meminfo: "MemAvailable: 4194304 MB\n"},
		{name: "missing unit", meminfo: "MemAvailable: 4194304\n"},
		{name: "extra fields", meminfo: "MemAvailable: 4194304 kB extra\n"},
		{name: "duplicate", meminfo: "MemAvailable: 4194304 kB\nMemAvailable: 2097152 kB\n"},
		{name: "empty", meminfo: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupTelemetryFixture(t)
			addTelemetryCard(t, fx.drmRoot, "card1", "8589934592\n", "1073741824\n")
			if err := os.WriteFile(fx.meminfo, []byte(tc.meminfo), 0o644); err != nil {
				t.Fatalf("write meminfo: %v", err)
			}
			t.Setenv("AINODE_GPU_CARD", "card1")

			if _, err := readMemory(); err == nil {
				t.Fatal("readMemory() expected error, got nil")
			}
		})
	}

	t.Run("missing meminfo file", func(t *testing.T) {
		fx := setupTelemetryFixture(t)
		addTelemetryCard(t, fx.drmRoot, "card1", "8589934592\n", "1073741824\n")
		if err := os.Remove(fx.meminfo); err != nil {
			t.Fatalf("remove meminfo: %v", err)
		}
		t.Setenv("AINODE_GPU_CARD", "card1")
		if _, err := readMemory(); err == nil {
			t.Fatal("readMemory() expected error, got nil")
		}
	})
}

func TestReadMemoryNVIDIAFallback(t *testing.T) {
	fx := setupTelemetryFixture(t)
	if err := os.MkdirAll(filepath.Join(fx.drmRoot, "card0", "device"), 0o755); err != nil {
		t.Fatalf("mkdir card0: %v", err)
	}

	lookedFor := ""
	ranName := ""
	var ranArgs []string
	telemetryLookPath = func(name string) (string, error) {
		lookedFor = name
		if name != "nvidia-smi" {
			return "", errors.New("unexpected lookup")
		}
		return "/fake/bin/nvidia-smi", nil
	}
	telemetryRunCommand = func(name string, args ...string) ([]byte, error) {
		ranName = name
		ranArgs = append([]string(nil), args...)
		return []byte("12288, 1024\n"), nil
	}

	got, err := readMemory()
	if err != nil {
		t.Fatalf("readMemory() error = %v", err)
	}
	want := Memory{Total: 12288, Used: 1024, RAMFree: 4096}
	if got != want {
		t.Fatalf("readMemory() = %+v, want %+v", got, want)
	}
	if lookedFor != "nvidia-smi" {
		t.Fatalf("LookPath looked for %q, want nvidia-smi", lookedFor)
	}
	if ranName != "/fake/bin/nvidia-smi" {
		t.Fatalf("RunCommand name = %q, want /fake/bin/nvidia-smi", ranName)
	}
	wantArgs := []string{"--query-gpu=memory.total,memory.used", "--format=csv,noheader,nounits"}
	if strings.Join(ranArgs, "\x00") != strings.Join(wantArgs, "\x00") {
		t.Fatalf("RunCommand args = %q, want %q", ranArgs, wantArgs)
	}
}

func TestReadMemoryNVIDIAMissing(t *testing.T) {
	fx := setupTelemetryFixture(t)
	if err := os.RemoveAll(fx.drmRoot); err != nil {
		t.Fatalf("remove drm root: %v", err)
	}

	if _, err := readMemory(); err == nil {
		t.Fatal("readMemory() expected error when no GPU and no nvidia-smi, got nil")
	}
}

func TestReadMemoryNVIDIAErrors(t *testing.T) {
	cases := []struct {
		name   string
		output string
		runErr error
	}{
		{name: "empty output", output: "\n"},
		{name: "multiple GPUs", output: "8192, 1024\n4096, 512\n"},
		{name: "missing field", output: "8192, 1024, 3\n"},
		{name: "non numeric", output: "abc, 1024\n"},
		{name: "negative", output: "-1, 0\n"},
		{name: "used exceeds total", output: "8192, 9000\n"},
		{name: "zero total", output: "0, 0\n"},
		{name: "command failure", runErr: errors.New("boom")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupTelemetryFixture(t)
			telemetryLookPath = func(string) (string, error) {
				return "/fake/bin/nvidia-smi", nil
			}
			telemetryRunCommand = func(string, ...string) ([]byte, error) {
				return []byte(tc.output), tc.runErr
			}

			if _, err := readMemory(); err == nil {
				t.Fatal("readMemory() expected error, got nil")
			}
		})
	}
}

func TestReadMemoryDoesNotUseNVIDIAWithAMD(t *testing.T) {
	fx := setupTelemetryFixture(t)
	addTelemetryCard(t, fx.drmRoot, "card1", "8589934592\n", "1073741824\n")
	telemetryLookPath = func(string) (string, error) {
		t.Fatalf("unexpected nvidia-smi lookup when AMD card is present")
		return "", nil
	}

	got, err := readMemory()
	if err != nil {
		t.Fatalf("readMemory() error = %v", err)
	}
	want := Memory{Total: 8192, Used: 1024, RAMFree: 4096}
	if got != want {
		t.Fatalf("readMemory() = %+v, want %+v", got, want)
	}
}

func TestCUDASelection(t *testing.T) {
	fx := setupTelemetryFixture(t)
	addTelemetryCard(t, fx.drmRoot, "card1", "8589934592\n", "1073741824\n")
	t.Setenv("AINODE_LLM_BACKEND", "cuda")
	telemetryLookPath = func(string) (string, error) { return "/fake/nvidia-smi", nil }
	telemetryRunCommand = func(string, ...string) ([]byte, error) { return []byte("12288, 1024\n"), nil }
	if got, err := readMemory(); err != nil || got.Total != 12288 {
		t.Fatalf("expected CUDA telemetry, got %+v, %v", got, err)
	}
	t.Setenv("AINODE_GPU_CARD", "card1")
	if _, err := readMemory(); err == nil {
		t.Fatal("accepted conflicting AMD and CUDA selection")
	}
}

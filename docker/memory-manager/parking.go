package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// Only use a private, bounded tmpfs shared with the engine. Never derive
// filesystem paths from model names, request headers or client session IDs.
func checkSlots(dir string) (int, error) {
	var st syscall.Statfs_t
	if !filepath.IsAbs(dir) || syscall.Statfs(dir, &st) != nil || st.Type != 0x01021994 {
		return 0, errors.New("slots must be on a private tmpfs")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return 0, errors.New("slots directory must have mode 0700")
	}
	return int((st.Blocks*uint64(st.Bsize) + (1 << 20) - 1) >> 20), nil
}

// Snapshot metadata is intentionally not persisted across restarts. The
// upstream may have changed weights; never replay an unidentified cache.
func clearOrphans(dir string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	owned := regexp.MustCompile(`^ainode-[0-9a-f]{32}\.slot$`)
	for _, file := range files {
		if file.Type().IsRegular() && owned.MatchString(file.Name()) {
			if err := os.Remove(filepath.Join(dir, file.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

type snapshot struct {
	b           *backend
	model, file string
	size        int
}

func (m *manager) parked(b *backend) int {
	n := 0
	for _, p := range m.slots {
		if b == nil || p.b == b {
			n += p.size
		}
	}
	return n
}
func (m *manager) discard(i int) error {
	s := m.slots[i]
	if err := os.Remove(filepath.Join(s.b.Slots, s.file)); err != nil && !os.IsNotExist(err) {
		return err
	}
	m.slots = append(m.slots[:i], m.slots[i+1:]...)
	return nil
}
func (m *manager) trim() error {
	for len(m.slots) > 0 && (len(m.slots) > m.policy.ParkModels || m.parked(nil) > m.policy.ParkMiB) {
		if err := m.discard(0); err != nil {
			return err
		}
	}
	return nil
}
func (m *manager) park(ctx context.Context, b *backend) {
	if b.Slots == "" || m.policy.ParkModels == 0 || m.policy.ParkMiB == 0 {
		return
	}
	// Never evict the cache we are switching *to* to park the outgoing model.
	if m.resuming != nil && m.policy.ParkModels == 1 {
		return
	}
	// Save is a single upstream operation with no byte-limit parameter.
	// Reserve room for the whole mount even if retention is lower.
	scratch := max(m.policy.ParkMiB, b.slotLimitMiB)
	mem, err := m.memory()
	if err != nil || mem.RAMFree <= m.policy.RAMFloor+scratch {
		m.notice = "Skipped snapshot: RAM safety floor"
		return
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return
	}
	file := "ainode-" + hex.EncodeToString(nonce[:]) + ".slot"
	path := filepath.Join(b.Slots, file)
	err = b.slot(ctx, b.model, file, "save")
	fi, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !fi.Mode().IsRegular() || fi.Size() == 0 || fi.Size() > int64(m.policy.ParkMiB)<<20 {
		os.Remove(path)
		m.notice = "Snapshot unavailable or too large; next request will replay its prompt"
		return
	}
	for i := len(m.slots) - 1; i >= 0; i-- {
		if s := m.slots[i]; s.b == b && s.model == b.model {
			if m.discard(i) != nil {
				os.Remove(path)
				return
			}
		}
	}
	size := int((fi.Size() + (1 << 20) - 1) >> 20)
	if m.resuming != nil && m.parked(nil)+size > m.policy.ParkMiB {
		os.Remove(path)
		return
	}
	if m.resuming != nil && len(m.slots) >= m.policy.ParkModels && m.slots[0].file == m.resuming.file {
		if m.discard(1) != nil {
			os.Remove(path)
			return
		}
	}
	m.slots = append(m.slots, snapshot{b, b.model, file, size})
	if m.trim() != nil {
		m.notice = "Could not prune snapshot files"
	}
}
func (m *manager) restore(ctx context.Context, b *backend) {
	for i, s := range m.slots {
		if s.b == b && s.model == b.model {
			if err := b.slot(ctx, s.model, s.file, "restore"); err != nil {
				m.notice = "Restore failed; replaying prompt"
			} else {
				m.notice = "Restored " + b.Name + " context"
			}
			if m.discard(i) != nil {
				m.notice = "Could not remove consumed snapshot"
			}
			return
		}
	}
}

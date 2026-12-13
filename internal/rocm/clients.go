package rocm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Busy reports per-GPU KFD compute queues and resident VRAM. Check both:
// an idle queue can retain a device and a process can hold memory without queues.
func Busy(ctx context.Context, kfd, proc string, devices []Device, allowManaged func(string, string) bool) (map[string]bool, error) {
	byID := map[uint32]string{}
	for _, d := range devices {
		byID[d.KFDID] = d.GPU.UUID
	}
	busy := map[string]bool{}
	root := filepath.Join(kfd, "proc")
	procs, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read KFD process table: %w", err)
	}
	for _, p := range procs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := strconv.ParseUint(p.Name(), 10, 32); err != nil {
			continue
		}
		used, err := processGPUs(filepath.Join(root, p.Name()), byID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if _, statErr := os.Stat(filepath.Join(root, p.Name())); errors.Is(statErr, os.ErrNotExist) {
					continue
				}
			}
			return nil, err
		}
		var cgroup string
		if len(used) > 0 && allowManaged != nil {
			raw, err := os.ReadFile(filepath.Join(proc, p.Name(), "cgroup"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			cgroup = strings.TrimSpace(string(raw))
		}
		for id := range used {
			if allowManaged == nil || cgroup == "" || !allowManaged(cgroup, id) {
				busy[id] = true
			}
		}
	}
	return busy, nil
}

func processGPUs(dir string, byID map[uint32]string) (map[string]bool, error) {
	used := map[string]bool{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "context_") {
			subdir := filepath.Join(dir, e.Name())
			child, err := processGPUs(subdir, byID)
			if errors.Is(err, os.ErrNotExist) {
				if _, e := os.Stat(subdir); errors.Is(e, os.ErrNotExist) {
					continue
				}
			}
			if err != nil {
				return nil, err
			}
			for id := range child {
				used[id] = true
			}
			continue
		}
		suffix, ok := strings.CutPrefix(e.Name(), "vram_")
		if !ok {
			continue
		}
		id, err := strconv.ParseUint(suffix, 10, 32)
		if err != nil {
			return nil, err
		}
		if uuid := byID[uint32(id)]; uuid != "" {
			size, err := readNumber(filepath.Join(dir, e.Name()), 64)
			if err != nil {
				return nil, err
			}
			if size > 0 {
				used[uuid] = true
			}
		}
	}
	queues := filepath.Join(dir, "queues")
	list, err := os.ReadDir(queues)
	if err != nil {
		return nil, err
	}
	for _, q := range list {
		id, err := readNumber(filepath.Join(queues, q.Name(), "gpuid"), 32)
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(filepath.Join(queues, q.Name())); errors.Is(statErr, os.ErrNotExist) {
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		if uuid := byID[uint32(id)]; uuid != "" {
			used[uuid] = true
		}
	}
	return used, nil
}

package clusterops

import (
	"slices"
	"strings"
	"sync"
)

// fileLocks retains entries only while an operation owns or is waiting for
// them. Keys include user-controlled paths, so an unbounded cache is unsafe.
type fileLocks struct {
	mu      sync.Mutex
	entries map[string]*fileLock
}
type fileLock struct {
	sync.RWMutex
	refs int
}

func (l *fileLocks) reference(key string) (*fileLock, func()) {
	l.mu.Lock()
	if l.entries == nil {
		l.entries = make(map[string]*fileLock)
	}
	entry := l.entries[key]
	if entry == nil {
		entry = &fileLock{}
		l.entries[key] = entry
	}
	entry.refs++
	l.mu.Unlock()
	return entry, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.entries, key)
		}
	}
}

func (l *fileLocks) acquire(key string, write bool) func() {
	entry, done := l.reference(key)
	if write {
		entry.Lock()
		return func() { entry.Unlock(); done() }
	}
	entry.RLock()
	return func() { entry.RUnlock(); done() }
}

// A legacy tree can contain mixed ownership. Protect a subtree across the
// authorization check and file operation. Lock both rename endpoints in order.
func (s *Service) legacyPaths(id string, write bool, paths ...string) func() {
	var roots []string
	for _, path := range paths {
		if path != "" {
			root, _, _ := strings.Cut(path, "/")
			roots = append(roots, root)
		}
	}
	slices.Sort(roots)
	var releases []func()
	for _, root := range slices.Compact(roots) {
		releases = append(releases, s.legacyFiles.acquire(id+"\x00"+root, write))
	}
	return func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
}

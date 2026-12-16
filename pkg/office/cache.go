package office

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/quantumx-apps/go-office/internal/changes"
	"github.com/quantumx-apps/go-office/internal/ws"
)

const (
	defaultCacheTTL        = 24 * time.Hour
	defaultCacheJanitor    = 15 * time.Minute
	defaultCacheMaxEntries = 256
)

type cacheJanitor struct {
	mu       sync.Mutex
	dir      string
	ttl      time.Duration
	maxDirs  int
	ticker   *time.Ticker
	stopCh   chan struct{}
	stopped  bool
	onRemove func(docKey string)
}

func newCacheJanitor(dir string, ttl time.Duration, maxDirs int, onRemove func(string)) *cacheJanitor {
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	if maxDirs <= 0 {
		maxDirs = defaultCacheMaxEntries
	}
	return &cacheJanitor{
		dir:      dir,
		ttl:      ttl,
		maxDirs:  maxDirs,
		onRemove: onRemove,
	}
}

func (j *cacheJanitor) start() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.ticker != nil || j.stopped {
		return
	}
	j.ticker = time.NewTicker(defaultCacheJanitor)
	j.stopCh = make(chan struct{})
	go j.loop()
}

func (j *cacheJanitor) loop() {
	for {
		select {
		case <-j.ticker.C:
			j.sweep()
		case <-j.stopCh:
			return
		}
	}
}

func (j *cacheJanitor) stop() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.stopped {
		return
	}
	j.stopped = true
	if j.ticker != nil {
		j.ticker.Stop()
	}
	if j.stopCh != nil {
		close(j.stopCh)
	}
}

func (j *cacheJanitor) sweep() {
	entries, err := os.ReadDir(j.dir)
	if err != nil {
		return
	}
	now := time.Now()
	type item struct {
		name    string
		modTime time.Time
	}
	var dirs []item
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		dirs = append(dirs, item{name: ent.Name(), modTime: info.ModTime()})
	}
	sort.Slice(dirs, func(i, k int) bool { return dirs[i].modTime.Before(dirs[k].modTime) })
	remaining := len(dirs)
	for _, d := range dirs {
		if now.Sub(d.modTime) <= j.ttl && remaining <= j.maxDirs {
			break
		}
		if j.remove(d.name) {
			remaining--
		}
	}
}

func (j *cacheJanitor) remove(docKey string) bool {
	if docKey == "" {
		return false
	}
	dir := filepath.Join(j.dir, docKey)
	removed := false
	_ = changes.WithDirLock(dir, func() error {
		if ws.HasActiveDocumentSession(docKey) {
			return nil
		}
		// Preserve malformed or unreadable recovery data as well as valid edits.
		// This check and removal share the journal lock with Append.
		journal := filepath.Join(dir, "changes", changes.FileName)
		raw, err := os.ReadFile(journal)
		if !os.IsNotExist(err) {
			var blobs []string
			if err != nil || json.Unmarshal(raw, &blobs) != nil || blobs == nil || len(blobs) != 0 {
				return nil
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		removed = true
		if j.onRemove != nil {
			j.onRemove(docKey)
		}
		return nil
	})
	return removed
}

func cacheDirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// NewCacheJanitorForTest creates a janitor for unit tests.
func NewCacheJanitorForTest(dir string, ttl time.Duration, maxDirs int, onRemove func(string)) *cacheJanitor {
	return newCacheJanitor(dir, ttl, maxDirs, onRemove)
}

// SweepOnce runs a single cache cleanup pass.
func (j *cacheJanitor) SweepOnce() {
	j.sweep()
}

func cacheDirCount(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			n++
		}
	}
	return n
}

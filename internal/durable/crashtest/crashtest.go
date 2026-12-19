// Package crashtest models a power cut for tests: a directory entry is lost
// unless its directory was synced after the entry was made. Real filesystems
// often keep more than that, which is why a missing sync goes unnoticed.
package crashtest

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/durable"
)

// Disk records what each directory held when it was last synced.
type Disk struct {
	mu     sync.Mutex
	synced map[string]map[string]os.FileInfo
	// Fail, if set, is asked before every sync and fails it with its error.
	Fail func(dir string) error
}

// Watch replaces durable.SyncDir until the test ends.
func Watch(t *testing.T) *Disk {
	t.Helper()
	d := &Disk{synced: map[string]map[string]os.FileInfo{}}
	orig := durable.SyncDir
	durable.SyncDir = func(dir string) error {
		if d.Fail != nil {
			if err := d.Fail(dir); err != nil {
				return err
			}
		}
		// Listed before the sync: an entry made during it may or may not be
		// saved, so it does not count.
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		if err := orig(dir); err != nil {
			return err
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		// Added to what earlier syncs saved, not in place of it: syncs of one
		// directory overlap and may finish in another order.
		held := d.synced[filepath.Clean(dir)]
		if held == nil {
			held = map[string]os.FileInfo{}
			d.synced[filepath.Clean(dir)] = held
		}
		for _, e := range entries {
			if fi, err := e.Info(); err == nil {
				held[e.Name()] = fi
			}
		}
		return nil
	}
	t.Cleanup(func() { durable.SyncDir = orig })
	return d
}

// Lost returns the first name on the way from base to path that a power cut
// now would lose, or "" if path survives.
func (d *Disk) Lost(base, path string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	lost := ""
	for p := filepath.Clean(path); p != filepath.Clean(base) && p != filepath.Dir(p); p = filepath.Dir(p) {
		now, err := os.Lstat(p)
		was, ok := d.synced[filepath.Dir(p)][filepath.Base(p)]
		if err != nil || !ok || !os.SameFile(now, was) {
			lost = p
		}
	}
	return lost
}

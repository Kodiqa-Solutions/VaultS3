package durable

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// hook replaces SyncDir for the test and returns the directories synced.
func hook(t *testing.T, fn func(dir string) error) *[]string {
	t.Helper()
	var got []string
	orig := SyncDir
	SyncDir = func(dir string) error {
		got = append(got, dir)
		if fn != nil {
			if err := fn(dir); err != nil {
				return err
			}
		}
		return orig(dir)
	}
	t.Cleanup(func() { SyncDir = orig })
	return &got
}

func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// A directory made again while its old tree is being removed is a new one,
// whatever was known about the old one, and is not recorded until the removal
// is over.
func TestRecreatedDuringRemovalIsSynced(t *testing.T) {
	root := t.TempDir()
	b := filepath.Join(root, "b")
	mkdir(t, b)
	if err := EnsureDir(root, b); err != nil {
		t.Fatal(err)
	}
	got := hook(t, nil)
	tr := treeOf(root)
	err := tr.remove(&removal{dir: b, deep: true}, func() error {
		if err := os.RemoveAll(b); err != nil {
			return err
		}
		mkdir(t, b)
		return EnsureDir(root, b)
	})
	if err != nil || len(*got) != 1 {
		t.Fatalf("recreated during the removal: err=%v, synced %v, want the root once", err, *got)
	}
	if err := EnsureDir(root, b); err != nil || len(*got) != 2 {
		t.Fatalf("after the removal: err=%v, synced %v, want the root again", err, *got)
	}
}

// A sync under way while its directory is removed must not vouch for the one
// made after it, but still records the directories that stayed.
func TestRemovalDuringASyncOnlyForgetsItsOwnDirectory(t *testing.T) {
	root := t.TempDir()
	gone := filepath.Join(root, "stays", "gone")
	mkdir(t, gone)
	other := filepath.Join(root, "other", "x")
	mkdir(t, other)
	removed := false
	got := hook(t, func(string) error {
		if !removed {
			removed = true
			if err := RemoveDir(root, gone); err != nil {
				return err
			}
			// An unrelated removal as well: a steady stream of deletes must
			// not keep other paths from being remembered.
			return RemoveDir(root, other)
		}
		return nil
	})
	if err := EnsureDir(root, gone); err != nil {
		t.Fatal(err)
	}
	mkdir(t, gone)
	*got = nil
	if err := EnsureDir(root, gone); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 1 || (*got)[0] != filepath.Join(root, "stays") {
		t.Fatalf("synced %v, want only the parent of the directory that was removed", *got)
	}
}

// A removal that hangs on its disk must not stop writers.
func TestHungRemovalDoesNotBlockWriters(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a", "b")
	mkdir(t, dir)
	release, hung := make(chan struct{}), make(chan struct{})
	removalDone := make(chan struct{})
	go func() {
		defer close(removalDone)
		_ = treeOf(root).remove(&removal{dir: filepath.Join(root, "slow")}, func() error { close(hung); <-release; return nil })
	}()
	<-hung
	done := make(chan error, 1)
	go func() { done <- EnsureDir(root, dir) }()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("a write waits for a removal that hangs")
	}
	close(release)
	<-removalDone
}

// A directory above the configured one that cannot be synced does not stop the
// server from starting.
func TestMkdirAllToleratesAncestors(t *testing.T) {
	base := t.TempDir()
	hook(t, func(dir string) error {
		if dir == filepath.Dir(base) {
			return syscall.EIO
		}
		return nil
	})
	if err := MkdirAll(filepath.Join(base, "x", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestUnsupported(t *testing.T) {
	for _, e := range []error{syscall.EINVAL, syscall.EBADF, syscall.ENOTTY, syscall.ENOSYS, syscall.ENOTSUP} {
		if !unsupported(&os.PathError{Op: "sync", Path: "d", Err: e}) {
			t.Errorf("%v counts as a disk error", e)
		}
	}
	for _, e := range []error{nil, syscall.EIO, syscall.ENOSPC, os.ErrNotExist, errors.New("x")} {
		if unsupported(e) {
			t.Errorf("%v is ignored", e)
		}
	}
}

// A directory MkdirAll made itself and cannot make safe is an error every
// time, not only on the first attempt.
func TestMkdirAllFailsForItsOwnDirectories(t *testing.T) {
	base := t.TempDir()
	fail := true
	hook(t, func(dir string) error {
		if fail && dir == base {
			return syscall.EIO
		}
		return nil
	})
	for i := 0; i < 2; i++ {
		if err := MkdirAll(filepath.Join(base, "x", "data"), 0o755); !errors.Is(err, syscall.EIO) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	fail = false
	if err := MkdirAll(filepath.Join(base, "x", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A directory that a delete removed before EnsureDir looked is an error, so that
// the caller makes it again, and is not recorded as safe.
func TestEnsureDirOfARemovedDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a", "b")
	mkdir(t, dir)
	if err := RemoveDir(root, dir); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(root, dir); !os.IsNotExist(err) {
		t.Fatalf("a directory that is gone: %v", err)
	}
	mkdir(t, dir)
	got := hook(t, nil)
	if err := EnsureDir(root, dir); err != nil || len(*got) != 2 {
		t.Fatalf("made again: err=%v, synced %v, want both parents", err, *got)
	}
}

// An empty path, a setting left out, is not the working directory.
func TestMkdirAllRefusesAnEmptyPath(t *testing.T) {
	if err := MkdirAll("", 0o755); err == nil {
		t.Fatal("an empty path was accepted")
	}
}

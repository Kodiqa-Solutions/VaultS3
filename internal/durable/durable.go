// Package durable makes new directory entries survive a power loss.
//
// Syncing a file saves its bytes, not its name: the name lives in the parent
// directory, which has to be synced as well, and so does the name of every
// directory created on the way to it. Some filesystems save those as a side
// effect of syncing the file, but POSIX does not promise it (issue #66).
package durable

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
)

// SyncDir fsyncs a directory. It is a variable so a test can observe or fail
// the syncs. Nothing else replaces it.
//
// On a filesystem that cannot sync directories at all it does nothing: there
// is nothing a caller could do about it, and failing every write would not
// make any of them safer. That is logged once.
var SyncDir = syncDir

var warnUnsupported sync.Once

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		// Windows cannot flush a directory opened for reading ("Access is
		// denied"), and NTFS journals directory changes itself.
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if unsupported(err) {
		warnUnsupported.Do(func() {
			slog.Warn("this filesystem cannot sync directories, so a file written just before a power loss may be lost", "dir", dir, "error", err)
		})
		return nil
	}
	return err
}

// unsupported reports whether a directory fsync failed because the filesystem
// does not have it. Network and FUSE filesystems answer in different ways.
func unsupported(err error) bool {
	for _, e := range []error{syscall.EINVAL, syscall.EBADF, syscall.ENOTTY, errors.ErrUnsupported} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// tree remembers the directories below one root whose own name is already safe
// in their parent, so only the first write into a directory pays for its
// parents. Each root has its own: they may be on different disks.
//
// It is not enough to sync the directories a writer created itself: a second
// writer finds them existing and would acknowledge its object before the
// first one has synced them.
//
// The lock is never held during disk access, so a disk that hangs does not
// stop writers whose directories are known. A removal therefore announces
// itself first: from then until it is over its directories are neither trusted
// nor recorded, and a sync already under way does not record them either.
type tree struct {
	mu       sync.RWMutex
	safe     map[string]struct{}
	syncing  map[*syncOp]struct{}
	removing map[*removal]struct{}
}

// syncOp is an EnsureDir under way. Directories removed meanwhile are taken out
// of paths: what it synced may be the name of the one that is gone.
type syncOp struct{ paths map[string]struct{} }

type removal struct {
	dir  string
	deep bool // everything below dir as well
}

func (r *removal) covers(p string) bool {
	return p == r.dir || r.deep && relInside(r.dir, p)
}

// maxKnown bounds the memory of one tree. Past it the set starts over, which
// costs some repeated syncs and nothing else.
const maxKnown = 1 << 17

var trees sync.Map // root -> *tree

func treeOf(root string) *tree {
	if t, ok := trees.Load(root); ok {
		return t.(*tree)
	}
	t, _ := trees.LoadOrStore(root, &tree{
		safe: map[string]struct{}{}, syncing: map[*syncOp]struct{}{}, removing: map[*removal]struct{}{},
	})
	return t.(*tree)
}

// EnsureDir returns once the name of dir, and of every directory between it
// and root, is safe in its parent. Both must exist. The caller makes root
// itself safe (MkdirAll), and syncs dir for the entries inside it.
func EnsureDir(root, dir string) error {
	root, dir = filepath.Clean(root), filepath.Clean(dir)
	if !relInside(root, dir) {
		return nil
	}
	t := treeOf(root)
	var todo []string
	t.mu.RLock()
	for p := dir; p != root; p = filepath.Dir(p) {
		if _, ok := t.safe[p]; !ok {
			todo = append(todo, p)
		}
	}
	t.mu.RUnlock()
	if len(todo) == 0 {
		return nil
	}

	op := &syncOp{paths: map[string]struct{}{}}
	t.mu.Lock()
	for _, p := range todo {
		if !t.beingRemoved(p) {
			op.paths[p] = struct{}{}
		}
	}
	t.syncing[op] = struct{}{}
	t.mu.Unlock()

	// Looked at only now: a removal that ended before this point is seen here,
	// and one that starts later takes its directory out of op. Recording one
	// that is gone would leave the next of that name unsynced.
	_, err := os.Lstat(dir)
	for _, p := range todo {
		if err != nil {
			break
		}
		if err = SyncDir(filepath.Dir(p)); err != nil {
			break
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.syncing, op)
	if err != nil {
		return err
	}
	if len(t.safe)+len(op.paths) > maxKnown {
		t.safe = map[string]struct{}{}
	}
	for p := range op.paths {
		t.safe[p] = struct{}{}
	}
	return nil
}

func (t *tree) beingRemoved(p string) bool {
	for r := range t.removing {
		if r.covers(p) {
			return true
		}
	}
	return false
}

// remove runs fn, which removes what r covers.
func (t *tree) remove(r *removal, fn func() error) error {
	t.mu.Lock()
	t.removing[r] = struct{}{}
	t.forget(r)
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.removing, r)
		t.mu.Unlock()
	}()
	return fn()
}

func (t *tree) forget(r *removal) {
	drop := func(m map[string]struct{}) {
		if !r.deep {
			delete(m, r.dir)
			return
		}
		for p := range m {
			if r.covers(p) {
				delete(m, p)
			}
		}
	}
	drop(t.safe)
	for op := range t.syncing {
		drop(op.paths)
	}
}

// RemoveDir removes an empty directory below root. Directories that EnsureDir
// is used on have to be removed through here or RemoveTree, so that one created
// again under the same name is synced again.
func RemoveDir(root, dir string) error {
	dir = filepath.Clean(dir)
	return treeOf(filepath.Clean(root)).remove(&removal{dir: dir}, func() error { return rmdir(dir) })
}

// rmdir removes a directory and nothing else. os.Remove also removes a file,
// and deleting the folder marker "a/" took the data of the object "a" with it.
func rmdir(dir string) error {
	for {
		if err := syscall.Rmdir(dir); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// RemoveTree is os.RemoveAll for a directory below root.
func RemoveTree(root, dir string) error {
	dir = filepath.Clean(dir)
	return treeOf(filepath.Clean(root)).remove(&removal{dir: dir, deep: true}, func() error { return os.RemoveAll(dir) })
}

// Forget drops what is known about root, for one that others may have moved or
// emptied since.
func Forget(root string) {
	root = filepath.Clean(root)
	_ = treeOf(root).remove(&removal{dir: root, deep: true}, func() error { return nil })
}

// MkdirAll creates a directory the server keeps its state in and makes the
// name of it and of everything above it safe. A directory it has just made and
// cannot make safe is an error, and is taken away again so that the next
// attempt starts over. What was there before may be a mount point or belong to
// someone else: not being able to sync that is reported, and does not stop the
// server from starting.
func MkdirAll(path string, perm os.FileMode) error {
	if path == "" {
		return os.MkdirAll(path, perm) // an error, where Abs makes it the working directory
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	var made []string // deepest first
	for p := abs; ; p = filepath.Dir(p) {
		// A root that is not there (an unmapped drive on Windows) is its own
		// parent: MkdirAll below reports it.
		if _, err := os.Stat(p); !os.IsNotExist(err) || filepath.Dir(p) == p {
			break
		}
		made = append(made, p)
	}
	if err := os.MkdirAll(abs, perm); err != nil {
		return err
	}
	for i, p := 0, filepath.Dir(abs); ; i, p = i+1, filepath.Dir(p) {
		if err := SyncDir(p); err != nil {
			if i < len(made) && !errors.Is(err, fs.ErrPermission) {
				for _, m := range made {
					_ = os.Remove(m)
				}
				return err
			}
			level := slog.LevelWarn
			if errors.Is(err, fs.ErrPermission) {
				level = slog.LevelDebug // usual above a data directory
			}
			slog.Log(context.Background(), level, "could not sync a directory above one the server uses", "dir", p, "for", path, "error", err)
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}

// relInside reports whether p lies strictly below root.
func relInside(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

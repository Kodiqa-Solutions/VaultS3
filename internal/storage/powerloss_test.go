package storage

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/durable"
	"github.com/Kodiqa-Solutions/VaultS3/internal/durable/crashtest"
)

// Regression (issue #66): only the last directory of a new object was synced,
// so a power loss could drop a directory above it, and the object with it.
func TestAcknowledgedWritesSurviveAPowerLoss(t *testing.T) {
	disk := crashtest.Watch(t)
	base := t.TempDir()
	fs, err := NewFileSystem(filepath.Join(base, "new", "data"))
	if err != nil {
		t.Fatal(err)
	}
	check := func(what, path string) {
		t.Helper()
		if lost := disk.Lost(base, path); lost != "" {
			t.Errorf("%s: a power loss drops %s", what, lost)
		}
	}
	put := func(key string) {
		t.Helper()
		if _, _, err := fs.PutObject("b", key, strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
		check("PUT "+key, fs.ObjectPath("b", key))
	}
	check("data dir", fs.DataDir())
	if err := fs.CreateBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	check("bucket", filepath.Join(fs.DataDir(), "b"))
	put("d1/d2/d3/k")
	put("d1/d2/other/k")
	put("flat")
	if _, _, err := fs.PutObject("b", "m1/m2/", strings.NewReader(""), 0); err != nil {
		t.Fatal(err)
	}
	check("folder marker", filepath.Join(fs.DataDir(), "b", "m1", "m2"))
	if _, _, err := fs.PutObjectVersion("b", "v/k", "v1", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	check("version", fs.versionPath("b", "v/k", "v1"))

	// A directory removed with its last object is a new one when it comes
	// back, whatever was known about the old one.
	if err := fs.DeleteObject("b", "d1/d2/d3/k"); err != nil {
		t.Fatal(err)
	}
	put("d1/d2/d3/k")
	if err := fs.DeleteBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	if err := fs.CreateBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	put("d1/d2/d3/k")
}

// Two uploads into the same new directories: the one that finds them existing
// must not be acknowledged before they are synced either.
func TestConcurrentWritesIntoANewDirectorySurvive(t *testing.T) {
	disk := crashtest.Watch(t)
	base := t.TempDir()
	fs, err := NewFileSystem(base)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := fmt.Sprintf("n%d/a/b/k%d", i/8, i)
			if _, _, err := fs.PutObject("b", key, strings.NewReader("x"), 1); err != nil {
				t.Error(err)
				return
			}
			if lost := disk.Lost(base, fs.ObjectPath("b", key)); lost != "" {
				t.Errorf("acknowledged %s, but a power loss drops %s", key, lost)
			}
		}()
	}
	wg.Wait()
}

// A parent directory that cannot be synced fails the write, and is not
// remembered as safe: the next write syncs it.
func TestFailedParentSyncIsNotForgotten(t *testing.T) {
	disk := crashtest.Watch(t)
	base := t.TempDir()
	fs, err := NewFileSystem(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.CreateBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	bad := errors.New("disk error")
	disk.Fail = func(dir string) error {
		if dir == filepath.Join(base, "b") {
			return bad
		}
		return nil
	}
	if _, _, err := fs.PutObject("b", "p/q/k", strings.NewReader("x"), 1); !errors.Is(err, bad) {
		t.Fatalf("PUT with a failing parent sync: %v", err)
	}
	disk.Fail = nil
	if _, _, err := fs.PutObject("b", "p/q/k", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	if lost := disk.Lost(base, fs.ObjectPath("b", "p/q/k")); lost != "" {
		t.Fatalf("a power loss drops %s", lost)
	}
}

// Once its directories are known to be safe, a write syncs its own directory
// and nothing else.
func TestKnownDirectoriesAreNotSyncedAgain(t *testing.T) {
	disk := crashtest.Watch(t)
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	disk.Fail = func(string) error { n++; return nil }
	for i, want := range []int{5, 1, 1} { // b, d1, d2, d3 and the file itself; then only the file
		n = 0
		if _, _, err := fs.PutObject("b", fmt.Sprintf("d1/d2/d3/k%d", i), strings.NewReader("x"), 1); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("PUT %d synced %d directories, want %d", i, n, want)
		}
	}
}

func TestPackedVolumesSurviveAPowerLoss(t *testing.T) {
	disk := crashtest.Watch(t)
	base := t.TempDir()
	fs, err := NewFileSystem(filepath.Join(base, "data"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPackedEngine(fs, 1<<20, 64) // a new volume every few objects
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	if lost := disk.Lost(base, filepath.Join(p.dir, "index.db")); lost != "" {
		t.Fatalf("a power loss drops the volume index: %s", lost)
	}
	for i := 0; i < 20; i++ {
		key := fmt.Sprintf("k%d", i)
		if _, _, err := p.PutObject("b", key, strings.NewReader("some object data "+key), -1+18+int64(len(key))); err != nil {
			t.Fatal(err)
		}
		loc, ok := p.getLoc("b", key)
		if !ok {
			t.Fatalf("%s was not packed", key)
		}
		if lost := disk.Lost(base, p.volPath(loc.Vol)); lost != "" {
			t.Fatalf("acknowledged %s, but a power loss drops %s", key, lost)
		}
	}
	if vols, _ := filepath.Glob(filepath.Join(p.dir, "vol-*.dat")); len(vols) < 3 {
		t.Fatalf("setup: only %d volumes", len(vols))
	}
}

// A write that fails because a parent directory cannot be synced leaves the
// object that was there, not the new bytes under the old record.
func TestFailedParentSyncKeepsTheOldObject(t *testing.T) {
	base := t.TempDir()
	fs, err := NewFileSystem(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fs.PutObject("b", "p/k", strings.NewReader("old"), 3); err != nil {
		t.Fatal(err)
	}
	durable.Forget(base) // as after a restart
	disk := crashtest.Watch(t)
	bad := errors.New("disk error")
	disk.Fail = func(dir string) error {
		if dir == base {
			return bad
		}
		return nil
	}
	if _, _, err := fs.PutObject("b", "p/k", strings.NewReader("new"), 3); !errors.Is(err, bad) {
		t.Fatalf("PUT: %v", err)
	}
	rc, _, err := fs.GetObject("b", "p/k")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	if got, _ := io.ReadAll(rc); string(got) != "old" {
		t.Fatalf("the failed write left %q", got)
	}
	entries, _ := os.ReadDir(filepath.Join(base, "b", "p"))
	if len(entries) != 1 {
		t.Fatalf("the failed write left files behind: %v", entries)
	}
}

// Deletes clean up the folders they empty, also while a write is going on in
// them.
func TestWritesRacingFolderCleanup(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	disk := crashtest.Watch(t)
	// The delete lands exactly between the rename and the sync after it.
	target := filepath.Join(fs.DataDir(), "b", "new", "a")
	armed := true
	disk.Fail = func(dir string) error {
		if armed && dir == target {
			armed = false
			return fs.DeleteObject("b", "new/a/k")
		}
		return nil
	}
	// The delete took the new file: reporting it stored would have the caller
	// record an object that lists and cannot be read.
	if _, _, err := fs.PutObject("b", "new/a/k", strings.NewReader("x"), 1); err == nil && !fs.ObjectExists("b", "new/a/k") {
		t.Error("a PUT whose file was deleted meanwhile was reported as stored")
	}
	// A folder marker whose folder is removed between making it and syncing it
	// is made again.
	armedDir := filepath.Join(fs.DataDir(), "b", "m")
	armed = true
	disk.Fail = func(dir string) error {
		if armed && dir == armedDir {
			armed = false
			return fs.DeleteObject("b", "m/n/gone")
		}
		return nil
	}
	if _, _, err := fs.PutObject("b", "m/n/", strings.NewReader(""), 0); err != nil {
		t.Errorf("folder marker racing a DELETE: %v", err)
	}
	if lost := disk.Lost(fs.DataDir(), filepath.Join(armedDir, "n")); lost != "" {
		t.Errorf("the folder marker was answered, but a power loss drops %s", lost)
	}
}

// Uploads and deletes of different keys in one folder: each delete may find
// the folder empty and remove it just before an upload writes into it, which
// failed about 2% of these uploads.
func TestUploadsSurviveCleanupOfTheirFolder(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fs.SetSyncDirs(false) // the syncs only hide the window
	orig := syncFile
	syncFile = func(*os.File) error { return nil }
	defer func() { syncFile = orig }()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5000; i++ {
				key := fmt.Sprintf("a/mp/%d-%d", w, i)
				if _, _, err := fs.PutObject("b", key, strings.NewReader("x"), 1); err != nil {
					t.Errorf("PUT %s: %v", key, err)
					return
				}
				if err := fs.DeleteObject("b", key); err != nil {
					t.Errorf("DELETE %s: %v", key, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// The folder marker "a/" and the object "a" are different keys at the same
// path. Deleting the marker removed the object's data.
func TestDeletingAFolderMarkerKeepsTheObjectOfThatName(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fs.PutObject("b", "a", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	if err := fs.DeleteObject("b", "a/"); err != nil {
		t.Fatal(err)
	}
	if !fs.ObjectExists("b", "a") {
		t.Fatal("deleting a/ removed the data of a")
	}
	// The marker's own folder still goes.
	if _, _, err := fs.PutObject("b", "m/", strings.NewReader(""), 0); err != nil {
		t.Fatal(err)
	}
	if err := fs.DeleteObject("b", "m/"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fs.DataDir(), "b", "m")); !os.IsNotExist(err) {
		t.Fatalf("the marker's folder is still there: %v", err)
	}
}

// The same for the null version, which a bucket with versioning suspended
// replaces in place: "a/" and "a" had one file.
func TestFolderMarkerNullVersionKeepsTheObjectOfThatName(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fs.PutObjectVersion("b", "a", "null", strings.NewReader("data"), 4); err != nil {
		t.Fatal(err)
	}
	for name, op := range map[string]func() error{
		"PUT": func() error {
			_, _, err := fs.PutObjectVersion("b", "a/", "null", strings.NewReader(""), 0)
			return err
		},
		"DELETE": func() error { return fs.DeleteObjectVersion("b", "a/", "null") },
	} {
		if err := op(); err != nil {
			t.Fatalf("%s a/: %v", name, err)
		}
		rc, size, err := fs.GetObjectVersion("b", "a", "null")
		if err != nil || size != 4 {
			t.Fatalf("%s a/ changed a: %d bytes, %v", name, size, err)
		}
		_ = rc.Close()
	}
	if _, _, err := fs.GetObjectVersion("b", "a/", "null"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the marker answers with the data of a: %v", err)
	}
}

package storage

import (
	"io"
	"os"
	"strings"
	"testing"
)

func keyFree(key string) bool {
	unlock, ok := TryLockObjectKey("b", key)
	if ok {
		unlock()
	}
	return ok
}

// The lock is taken with the last byte, not while the source may still stall,
// and before the engine puts the object in place.
func TestBodyLockIsTakenWithTheLastByte(t *testing.T) {
	for name, size := range map[string]int64{"known size": 6, "unknown size": -1} {
		t.Run(name, func(t *testing.T) {
			r, w := io.Pipe()
			b := NewBodyLock("b", name, r, size)
			buf := make([]byte, 3)
			go func() { _, _ = w.Write([]byte("abc")) }()
			if _, err := io.ReadFull(b, buf); err != nil {
				t.Fatal(err)
			}
			if !keyFree(name) {
				t.Fatal("locked while the source may still stall")
			}
			go func() { _, _ = w.Write([]byte("def")); _ = w.Close() }()
			if _, err := io.ReadFull(b, buf); err != nil {
				t.Fatal(err)
			}
			if size < 0 {
				if _, err := b.Read(buf); err != io.EOF {
					t.Fatal(err)
				}
			}
			if keyFree(name) {
				t.Fatal("the body is complete and the key is not locked")
			}
			b.Hold() // once only
			b.Release()
			if !keyFree(name) {
				t.Fatal("still locked after the release")
			}
			_, _ = b.Read(buf)
			b.Hold()
			if !keyFree(name) {
				t.Fatal("a read after the release took the lock for good")
			}
		})
	}
}

// Through an engine: the object appears only once the key is locked.
func TestBodyLockCoversTheInstall(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := NewBodyLock("b", "k", strings.NewReader("data"), 4)
	defer b.Release()
	orig := syncFile
	defer func() { syncFile = orig }()
	locked := false
	syncFile = func(f *os.File) error { locked = !keyFree("k"); return orig(f) }
	if _, _, err := fs.PutObject("b", "k", b, 4); err != nil {
		t.Fatal(err)
	}
	if !locked {
		t.Fatal("the object was put in place without the lock")
	}
}

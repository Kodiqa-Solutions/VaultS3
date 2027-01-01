//go:build !windows

package fuse

import (
	"context"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	gofuse "github.com/hanwen/go-fuse/v2/fuse"
)

// lookupFile builds the inode Lookup makes for key, without a kernel mount.
func lookupFile(t *testing.T, v *VaultFS, key string) *VaultFile {
	t.Helper()
	size, etag, err := v.headObject(key)
	if err != nil {
		t.Fatal(err)
	}
	return &VaultFile{cfg: v.cfg, client: v.client, key: key, size: size, etag: etag, blockCache: v.blockCache, metaCache: v.metaCache}
}

func openRead(t *testing.T, f *VaultFile) (string, syscall.Errno) {
	t.Helper()
	fh, _, errno := f.Open(context.Background(), 0)
	if errno != 0 {
		return "", errno
	}
	h := fh.(*VaultFileHandle)
	b, errno := readAll(t, h)
	return string(b), errno
}

// After another client overwrote a file, the handle opened before got ESTALE
// (EIO in the application), which is right, but the mount kept the old HEAD
// answer and the inode kept the old ETag, so every new open of the file failed
// the same way until the metadata TTL ran out, instead of reading the new
// version.
func TestFUSEReopenAfterOverwriteReadsTheNewVersion(t *testing.T) {
	srv := newRealS3(t)
	oldBody := strings.Repeat("A", defaultBlockSize+10)
	newBody := strings.Repeat("B", 2*defaultBlockSize+77) // a different length
	srv.put(t, "k", oldBody)

	v := srv.fs()
	v.metaCache = NewMetaCache(time.Hour, time.Hour) // the TTL must not hide the bug
	v.blockCache = NewBlockCache(8 << 20)
	f := lookupFile(t, v, "k")

	fh, _, errno := f.Open(context.Background(), 0)
	if errno != 0 {
		t.Fatalf("open errno=%v", errno)
	}
	oldH := fh.(*VaultFileHandle)
	rr, errno := oldH.Read(context.Background(), make([]byte, 100), 0)
	if errno != 0 {
		t.Fatalf("first read errno=%v", errno)
	}
	if b, _ := rr.Bytes(make([]byte, 100)); string(b) != oldBody[:100] {
		t.Fatal("first read mismatch")
	}

	// Another client overwrites the object through S3.
	other := &VaultWriteHandle{cfg: v.cfg, client: &http.Client{Timeout: 5 * time.Second}, key: "k", metaCache: NewMetaCache(time.Second, time.Second)}
	if _, errno := other.Write(context.Background(), []byte(newBody), 0); errno != 0 {
		t.Fatal(errno)
	}
	if errno := other.Flush(context.Background()); errno != 0 {
		t.Fatalf("overwrite errno=%v", errno)
	}

	// The old handle must not mix the two versions.
	if _, errno := oldH.Read(context.Background(), make([]byte, 100), defaultBlockSize); errno != syscall.ESTALE {
		t.Fatalf("old handle errno=%v, want ESTALE", errno)
	}

	// A Lookup after that (a new inode, as when the kernel dropped the entry)
	// does not get the old HEAD answer from the cache.
	if size, _, err := v.headObject("k"); err != nil || size != int64(len(newBody)) {
		t.Fatalf("Lookup HEAD size=%d err=%v, want %d", size, err, len(newBody))
	}
	v.metaCache.InvalidateObject("b", "k") // the inode below must refresh by itself

	// A new open of the same inode, right away, reads the new version.
	got, errno := openRead(t, f)
	if errno != 0 {
		t.Fatalf("reopen errno=%v, want the new version", errno)
	}
	if got != newBody {
		t.Fatalf("reopen read %d bytes starting %q, want the new %d", len(got), got[:4], len(newBody))
	}
	var out gofuse.AttrOut
	if f.Getattr(context.Background(), nil, &out); out.Size != uint64(len(newBody)) {
		t.Fatalf("Getattr size=%d, want %d", out.Size, len(newBody))
	}

	// The old handle still fails, and its retry does not throw away the
	// blocks the new open cached.
	if _, errno := oldH.Read(context.Background(), make([]byte, 100), defaultBlockSize); errno != syscall.ESTALE {
		t.Fatalf("old handle after reopen errno=%v, want ESTALE", errno)
	}
	f.mu.Lock()
	etag := f.etag
	f.mu.Unlock()
	if v.blockCache.Get("b", "k", etag, 0) == nil {
		t.Fatal("the old handle's retry dropped the new version's cached blocks")
	}
}

// A file deleted by another client opens with ENOENT once a read found it
// gone, rather than with the old size and ETag.
func TestFUSEReopenAfterDeleteIsENOENT(t *testing.T) {
	srv := newRealS3(t)
	srv.put(t, "k", "hello")
	v := srv.fs()
	v.metaCache = NewMetaCache(time.Hour, time.Hour)
	f := lookupFile(t, v, "k")
	fh, _, errno := f.Open(context.Background(), 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	srv.put(t, "k", "changed")
	if _, errno := readAll(t, fh.(*VaultFileHandle)); errno != syscall.ESTALE {
		t.Fatalf("errno=%v, want ESTALE", errno)
	}
	if errno := srv.fs().Unlink(context.Background(), "k"); errno != 0 {
		t.Fatal(errno)
	}
	if _, _, errno := f.Open(context.Background(), 0); errno != syscall.ENOENT {
		t.Fatalf("open after delete errno=%v, want ENOENT", errno)
	}
}

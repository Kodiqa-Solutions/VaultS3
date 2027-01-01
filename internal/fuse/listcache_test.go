//go:build !windows

package fuse

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// A folder with more than one page of keys listed only the first 1000, so ls,
// cp -r and rsync on the mount missed the rest without an error.
func TestFUSEListingFollowsEveryPage(t *testing.T) {
	srv := newRealS3(t)
	const n = 1003
	// The listing reads metadata only, so the records are written in one
	// batch, without data files, to keep the test fast.
	var metas []metadata.ObjectMeta
	for i := 0; i < n; i++ {
		metas = append(metas, metadata.ObjectMeta{Bucket: "b", Key: fmt.Sprintf("big/f%04d", i), Size: 1, ETag: "e", LastModified: time.Now().Unix()})
	}
	if err := srv.store.PutObjectMetaBatch(metas); err != nil {
		t.Fatal(err)
	}
	srv.put(t, "big/zsub/inner", "x")

	entries, err := srv.fs().doListObjects("big/", "/")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	files, dirs := 0, 0
	seen := map[string]bool{}
	for _, e := range entries {
		if seen[e.key] {
			t.Fatalf("%q listed twice", e.key)
		}
		seen[e.key] = true
		if e.isPrefix {
			dirs++
		} else {
			files++
		}
	}
	if files != n || dirs != 1 {
		t.Fatalf("listed %d files and %d folders, want %d and 1", files, dirs, n)
	}
	if !seen["big/f1002"] || !seen["big/zsub/"] {
		t.Fatal("the entries after the first page are missing")
	}
}

func readAll(t *testing.T, h *VaultFileHandle) ([]byte, syscall.Errno) {
	t.Helper()
	rr, errno := h.Read(context.Background(), make([]byte, h.size), 0)
	if errno != 0 {
		return nil, errno
	}
	b, _ := rr.Bytes(make([]byte, h.size))
	return b, 0
}

// The block cache was keyed by name only. After another client overwrote a
// file, a new open of it got the old cached blocks plus fresh ones of the new
// object, and a handle still open on the old version mixed the two as well.
func TestFUSEBlockCacheFollowsTheObjectVersion(t *testing.T) {
	srv := newRealS3(t)
	size := 2*defaultBlockSize + 10
	oldBody := strings.Repeat("A", size)
	newBody := strings.Repeat("B", size)
	srv.put(t, "k", oldBody)

	cache := NewBlockCache(8 << 20)
	client := &http.Client{Timeout: 5 * time.Second}
	open := func() *VaultFileHandle {
		v := srv.fs() // a fresh metadata cache, as after the TTL ran out
		sz, etag, err := v.headObject("k")
		if err != nil {
			t.Fatal(err)
		}
		return &VaultFileHandle{cfg: v.cfg, client: client, key: "k", size: sz, etag: etag, blockCache: cache}
	}

	// The first reader caches block 0 only.
	oldH := open()
	rr, errno := oldH.Read(context.Background(), make([]byte, 100), 0)
	if errno != 0 {
		t.Fatalf("first read errno=%v", errno)
	}
	if b, _ := rr.Bytes(make([]byte, 100)); !bytes.Equal(b, []byte(oldBody[:100])) {
		t.Fatal("first read mismatch")
	}

	srv.put(t, "k", newBody)

	// A file opened after the overwrite must show the new object only.
	got, errno := readAll(t, open())
	if errno != 0 {
		t.Fatalf("read after overwrite errno=%v", errno)
	}
	if string(got) != newBody {
		t.Fatalf("read after overwrite served old cached blocks: starts %q, block 1 starts %q", got[:4], got[defaultBlockSize:defaultBlockSize+4])
	}

	// The handle opened on the old version must not take blocks of the new
	// one: it gets ESTALE, never a mix.
	rr, errno = oldH.Read(context.Background(), make([]byte, 100), defaultBlockSize)
	if errno == 0 {
		b, _ := rr.Bytes(make([]byte, 100))
		t.Fatalf("an open handle on the old version read %q from the new one", b[:4])
	}
	if errno != syscall.ESTALE {
		t.Fatalf("errno=%v, want ESTALE", errno)
	}
}

// Nodes that quote an ETag differently (an erasure object served by a node
// before 5.0.23) must not make an unchanged object look overwritten.
func TestFUSENormalizeETag(t *testing.T) {
	for _, c := range [][2]string{{`"abc"`, `abc`}, {`W/"abc"`, `"abc"`}, {` "abc-2" `, `abc-2`}} {
		if normalizeETag(c[0]) != normalizeETag(c[1]) {
			t.Errorf("%q and %q compared different", c[0], c[1])
		}
	}
	if normalizeETag(`"abc"`) == normalizeETag(`"abd"`) {
		t.Error("different ETags compared equal")
	}
}

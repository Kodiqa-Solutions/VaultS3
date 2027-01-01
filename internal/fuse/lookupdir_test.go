//go:build !windows

package fuse

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	gofuse "github.com/hanwen/go-fuse/v2/fuse"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// countingTransport counts the ListObjectsV2 requests a client sends.
type countingTransport struct {
	lists atomic.Int32
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Query().Get("list-type") == "2" {
		c.lists.Add(1)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Looking a folder up only has to learn that something is stored under it.
// It used to list the whole folder, every page of it, for each name looked
// up, so a stat in a folder of a million keys read all of them.
func TestFUSELookupOfALargeFolderSendsOneListRequest(t *testing.T) {
	srv := newRealS3(t)
	var metas []metadata.ObjectMeta
	for i := 0; i < 1003; i++ {
		metas = append(metas, metadata.ObjectMeta{Bucket: "b", Key: fmt.Sprintf("big/f%04d", i), Size: 1, ETag: "e", LastModified: time.Now().Unix()})
	}
	if err := srv.store.PutObjectMetaBatch(metas); err != nil {
		t.Fatal(err)
	}
	ct := &countingTransport{}
	root := srv.fs()
	root.client = &http.Client{Timeout: 5 * time.Second, Transport: ct}
	// Gives root the inode state that NewInode needs, without mounting.
	fs.NewNodeFS(root, &fs.Options{})

	var out gofuse.EntryOut
	child, errno := root.Lookup(context.Background(), "big", &out)
	if errno != 0 || child == nil {
		t.Fatalf("lookup of the folder: errno %v", errno)
	}
	if out.Mode&syscall.S_IFDIR == 0 {
		t.Errorf("big is not shown as a folder: mode %o", out.Mode)
	}
	if n := ct.lists.Load(); n != 1 {
		t.Errorf("lookup of a folder of 1003 keys sent %d list requests, want 1", n)
	}

	// A name with nothing under it is not a folder.
	if _, errno := root.Lookup(context.Background(), "missing", &out); errno != syscall.ENOENT {
		t.Errorf("lookup of a missing name: errno %v, want ENOENT", errno)
	}
}

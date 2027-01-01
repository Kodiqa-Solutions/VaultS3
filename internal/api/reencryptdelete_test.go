package api

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// rewritingEngine reports every object as legacy and rewrites it the way
// rewriteThrough does, read in full then written back, with a hook between
// the two steps and one before the object is checked.
type rewritingEngine struct {
	storage.Engine
	beforeCheck func()
	between     func()
	rewrites    int
}

func (e *rewritingEngine) IsLegacyObject(bucket, key string) (bool, error) {
	if e.beforeCheck != nil {
		e.beforeCheck()
	}
	return true, nil
}

func (e *rewritingEngine) RewriteObject(bucket, key string) error {
	e.rewrites++
	rc, _, err := e.Engine.GetObject(bucket, key)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		return err
	}
	if e.between != nil {
		e.between()
	}
	_, _, err = e.Engine.PutObject(bucket, key, bytes.NewReader(data), int64(len(data)))
	return err
}

// deleteLikeS3 is what an S3 DELETE of the current object does: under the
// key's commit lock only, the data goes, then the record.
func deleteLikeS3(h *APIHandler, inner storage.Engine, bucket, key string) {
	defer storage.LockCommit(bucket, key)()
	inner.DeleteObject(bucket, key)
	h.store.DeleteObjectMeta(bucket, key)
}

func putForRewrite(t *testing.T, h *APIHandler, store *metadata.Store) {
	t.Helper()
	store.CreateBucket("b")
	h.engine.CreateBucketDir("b")
	if _, _, err := h.engine.PutObject("b", "k", bytes.NewReader([]byte("secret")), 6); err != nil {
		t.Fatal(err)
	}
	store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", Size: 6, ETag: `"e"`, LastModified: 1})
}

// A DELETE that ran between the rewrite's read and its write was undone on
// disk: the deleted bytes came back as a file with no record.
func TestReencryptRewriteDoesNotBringBackADeletedObject(t *testing.T) {
	h, store := newTestAPI(t)
	putForRewrite(t, h, store)
	inner := h.engine
	deleted := make(chan struct{})
	eng := &rewritingEngine{Engine: inner}
	eng.between = func() {
		go func() { deleteLikeS3(h, inner, "b", "k"); close(deleted) }()
		// Unguarded, the delete finishes here, before the write back.
		select {
		case <-deleted:
		case <-time.After(300 * time.Millisecond):
		}
	}
	h.engine = eng
	if rr := doRequest(h, "POST", "/reencrypt?apply=true", nil, getToken(t, h)); rr.Code != http.StatusOK {
		t.Fatalf("reencrypt: %d %s", rr.Code, rr.Body.String())
	}
	<-deleted
	if inner.ObjectExists("b", "k") {
		t.Fatal("the deleted object's data is back on disk after the rewrite")
	}
}

// An object deleted after it was listed and before its rewrite started must
// not be written again.
func TestReencryptSkipsAnObjectDeletedAfterListing(t *testing.T) {
	h, store := newTestAPI(t)
	putForRewrite(t, h, store)
	inner := h.engine
	eng := &rewritingEngine{Engine: inner}
	eng.beforeCheck = func() { deleteLikeS3(h, inner, "b", "k") }
	h.engine = eng
	if rr := doRequest(h, "POST", "/reencrypt?apply=true", nil, getToken(t, h)); rr.Code != http.StatusOK {
		t.Fatalf("reencrypt: %d %s", rr.Code, rr.Body.String())
	}
	if eng.rewrites != 0 || inner.ObjectExists("b", "k") {
		t.Fatalf("an object deleted after listing was rewritten (%d rewrites, on disk %v)", eng.rewrites, inner.ObjectExists("b", "k"))
	}
}

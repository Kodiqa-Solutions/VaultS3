package api

import (
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/bucketkeys"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// laggingStore is a cluster follower that has not yet applied a write the
// leader committed: the write lands here only when the node catches up.
type laggingStore struct {
	*metadata.Store
	behind   func()
	barriers int
}

func (l *laggingStore) ReadBarrier() error {
	l.barriers++
	if l.behind != nil {
		l.behind()
		l.behind = nil
	}
	return nil
}

// A shred on a node that was behind listed its own copy of the bucket, so a
// legal hold set a moment earlier through another node was not seen and the
// held object was destroyed with the bucket's key. A hold can be set on a
// bucket without object lock, so the bucket's setting must not matter.
func TestShredCatchesUpBeforeLookingForLockedObjects(t *testing.T) {
	h, store := newTestAPI(t)
	km, err := bucketkeys.NewManager(store, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	h.SetKeyManager(km)
	admin := getToken(t, h)
	if rr := doRequest(h, "POST", "/buckets", map[string]string{"name": "bkt"}, admin); rr.Code >= 300 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doRequest(h, "POST", "/buckets/bkt/encryption/enable", nil, admin); rr.Code != 200 {
		t.Fatalf("enable: %d %s", rr.Code, rr.Body.String())
	}
	if b, _ := store.GetBucket("bkt"); b == nil || b.ObjectLockEnabled {
		t.Fatal("the bucket should exist without object lock")
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "bkt", Key: "doc", Size: 1}); err != nil {
		t.Fatal(err)
	}
	lag := &laggingStore{Store: store, behind: func() {
		// The hold another node set, committed but not yet applied here.
		m, err := store.GetObjectMeta("bkt", "doc")
		if err != nil {
			t.Fatal(err)
		}
		m.LegalHold = true
		if err := store.PutObjectMeta(*m); err != nil {
			t.Fatal(err)
		}
	}}
	h.store = lag

	rr := doRequest(h, "POST", "/buckets/bkt/encryption/shred", nil, admin)
	if rr.Code != 409 {
		t.Errorf("shred over a hold set on another node: %d %s, want 409", rr.Code, rr.Body.String())
	}
	if lag.barriers == 0 {
		t.Error("the shred did not catch up with the cluster before looking for locked objects")
	}
	h.store = store
	if rr := doRequest(h, "GET", "/buckets/bkt/encryption", nil, admin); strings.Contains(rr.Body.String(), `"shredded":true`) {
		t.Fatal("the held object's bucket was shredded")
	}
}

// The dashboard's bucket delete on a node that was behind found the bucket
// empty and dropped, through the cluster, the record of an object written a
// moment earlier through another node.
func TestDeleteBucketCatchesUpBeforeDecidingItIsEmpty(t *testing.T) {
	h, store := newTestAPI(t)
	admin := getToken(t, h)
	if rr := doRequest(h, "POST", "/buckets", map[string]string{"name": "bkt"}, admin); rr.Code >= 300 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	lag := &laggingStore{Store: store, behind: func() {
		if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "bkt", Key: "doc", Size: 1, LegalHold: true}); err != nil {
			t.Fatal(err)
		}
	}}
	h.store = lag
	if rr := doRequest(h, "DELETE", "/buckets/bkt", nil, admin); rr.Code != 409 {
		t.Errorf("delete of a bucket holding an object written on another node: %d %s, want 409", rr.Code, rr.Body.String())
	}
	if m, err := store.GetObjectMeta("bkt", "doc"); err != nil || m == nil {
		t.Errorf("the object's record is gone: %v", err)
	}
}

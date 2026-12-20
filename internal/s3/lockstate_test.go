package s3

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// blinkingStore cannot answer its first read of an object's record.
type blinkingStore struct {
	metadata.StoreAPI
	reads int
}

func (s *blinkingStore) GetObjectMetaConsistent(b, k string) (*metadata.ObjectMeta, error) {
	if s.reads++; s.reads == 1 {
		return nil, metadata.ErrShardUnavailable
	}
	return s.StoreAPI.GetObjectMeta(b, k)
}

// Deleting version "null" of an object from before versioning looks for its lock
// in the current record. Not being able to read that is not "no lock".
func TestDeleteNullVersionRefusesWhenTheLockCannotBeRead(t *testing.T) {
	h, store, engine, _ := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := engine.PutObject("b", "k", strings.NewReader("held"), 4); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", Size: 4, LegalHold: true}); err != nil {
		t.Fatal(err)
	}
	o := *h.objects
	o.store = &blinkingStore{StoreAPI: o.store}
	_, err := o.deleteObjectVersion("b", "k", "null", false)
	var refused *deleteRefused
	if !errors.As(err, &refused) {
		t.Errorf("delete: %v, want a refusal", err)
	}
	if !engine.ObjectExists("b", "k") {
		t.Error("the held object's data is gone")
	}
}

// holdingReader puts the object under legal hold while its replacement is still
// being sent.
type holdingReader struct {
	r    io.Reader
	hold func()
}

func (h *holdingReader) Read(p []byte) (int, error) {
	if h.hold != nil {
		h.hold()
		h.hold = nil
	}
	return h.r.Read(p)
}

func TestPutRefusesAnObjectLockedDuringTheUpload(t *testing.T) {
	h, store, engine, _ := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := engine.PutObject("b", "k", strings.NewReader("held"), 4); err != nil {
		t.Fatal(err)
	}
	m := metadata.ObjectMeta{Bucket: "b", Key: "k", Size: 4}
	if err := store.PutObjectMeta(m); err != nil {
		t.Fatal(err)
	}
	body := &holdingReader{r: strings.NewReader("replacement"), hold: func() {
		m.LegalHold = true
		if err := store.PutObjectMeta(m); err != nil {
			t.Error(err)
		}
	}}
	_, err := h.objects.writeObject(newObject{bucket: "b", key: "k", body: body, size: 11})
	var re *reqError
	if !errors.As(err, &re) || re.code != "AccessDenied" {
		t.Errorf("upload: %v, want AccessDenied", err)
	}
	if n, err := engine.ObjectSize("b", "k"); err != nil || n != 4 {
		t.Errorf("the held object was replaced (%d bytes, %v)", n, err)
	}
	if cur, err := store.GetObjectMeta("b", "k"); err != nil || !cur.LegalHold {
		t.Errorf("the hold is gone: %+v %v", cur, err)
	}
}

// shardedFake has its records with a shard leader. The control group, which the
// barrier asks, has no answer, and this node's own copy is behind.
type shardedFake struct {
	*metadata.Store
	leader metadata.ObjectMeta
	err    error
}

func (s *shardedFake) ReadBarrier() error { return metadata.ErrShardUnavailable }
func (s *shardedFake) GetObjectMetaConsistent(string, string) (*metadata.ObjectMeta, error) {
	m := s.leader
	return &m, s.err
}
func (s *shardedFake) GetObjectVersionConsistent(string, string, string) (*metadata.ObjectMeta, error) {
	m := s.leader
	return &m, s.err
}

func TestShardedLockChecksAskTheShardLeader(t *testing.T) {
	_, store, _, _ := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketObjectLockEnabled("b", true); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"", "v1"} {
		f := &shardedFake{Store: store, leader: metadata.ObjectMeta{Bucket: "b", Key: "k"}}
		h := &ObjectHandler{store: f}
		if err := h.checkObjectLock("b", "k", version); err != nil {
			t.Errorf("version %q, not locked: %v, though its shard answers", version, err)
		}
		f.leader.LegalHold = true
		var re *reqError
		if err := h.checkObjectLock("b", "k", version); !errors.As(err, &re) || re.code != "AccessDenied" {
			t.Errorf("version %q, locked at the leader: %v", version, err)
		}
		f.err = metadata.ErrShardUnavailable
		if err := h.checkObjectLock("b", "k", version); !errors.As(err, &re) || re.status != http.StatusServiceUnavailable {
			t.Errorf("version %q, no shard leader: %v", version, err)
		}
	}
}

// cutOffStore cannot catch up with the leader.
type cutOffStore struct{ metadata.StoreAPI }

func (cutOffStore) ReadBarrier() error { return metadata.ErrShardUnavailable }

// These requests write a record back as they read it.
func TestRecordChangesRefuseAnOldRecord(t *testing.T) {
	h, store, _, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	h.objects.store = cutOffStore{h.objects.store}
	for _, c := range []struct{ method, query, body string }{
		{http.MethodPut, "legal-hold", "<LegalHold><Status>ON</Status></LegalHold>"},
		{http.MethodPut, "retention", "<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>2099-01-01T00:00:00Z</RetainUntilDate></Retention>"},
		{http.MethodPut, "tagging", "<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>"},
		{http.MethodDelete, "tagging", ""},
	} {
		resp := doSigned(t, c.method, ts.URL+"/b/k?"+c.query, []byte(c.body))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s %s: status %d, want 503", c.method, c.query, resp.StatusCode)
		}
	}
}

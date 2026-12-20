package metadata

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// "There is no such record" has to be told from every other error, also when
// another node answers: a file is removed on the strength of it.
func TestNotFoundIsToldFromOtherErrors(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_, metaErr := s.GetObjectMeta("b", "k")
	_, versionErr := s.GetObjectVersion("b", "k", "null")
	for _, err := range []error{metaErr, versionErr} {
		if !errors.Is(err, ErrRecordNotFound) {
			t.Errorf("%v is not a not-found", err)
		}
		// Through the answer of another shard member.
		raw, jerr := json.Marshal(shardErr(err))
		if jerr != nil {
			t.Fatal(jerr)
		}
		var resp ShardResponse
		if jerr := json.Unmarshal(raw, &resp); jerr != nil {
			t.Fatal(jerr)
		}
		if got := resp.err(); !errors.Is(got, ErrRecordNotFound) || got.Error() != err.Error() {
			t.Errorf("%v arrived as %v", err, got)
		}
	}
	if err := shardErr(ErrShardUnavailable).err(); errors.Is(err, ErrRecordNotFound) || !errors.Is(err, ErrShardUnavailable) {
		t.Errorf("unavailable arrived as %v", err)
	}

	if err := (ShardResponse{Error: metaErr.Error()}).err(); !errors.Is(err, ErrRecordNotFound) {
		t.Errorf("an older node's answer arrived as %v", err)
	}

	// During a snapshot restore the buckets are missing for a moment.
	if err := s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(objectsBucket); err != nil {
			return err
		}
		return tx.DeleteBucket(objectVersionsBucket)
	}); err != nil {
		t.Fatal(err)
	}
	_, metaErr = s.GetObjectMeta("b", "k")
	_, versionErr = s.GetObjectVersion("b", "k", "null")
	for _, err := range []error{metaErr, versionErr} {
		if !errors.Is(err, ErrShardUnavailable) || errors.Is(err, ErrRecordNotFound) {
			t.Errorf("a store being restored answered %v", err)
		}
	}
}

// A restore empties the buckets and fills them step by step: a record missing
// meanwhile may be a locked object's.
func TestMissingDuringARestoreIsNotNotFound(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.PutObjectMeta(ObjectMeta{Bucket: "b", Key: "there"}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(restoreStateBucket)
		if err != nil {
			return err
		}
		return b.Put(restoreInProgressKey, []byte("1"))
	}); err != nil {
		t.Fatal(err)
	}
	_, metaErr := s.GetObjectMeta("b", "k")
	_, versionErr := s.GetObjectVersion("b", "k", "null")
	_, bucketErr := s.GetBucket("not restored yet")
	if err := ApplyDefaultRetention(s, &ObjectMeta{Bucket: "not restored yet"}); err == nil {
		t.Error("an object would be stored without a retention nobody could read")
	}
	for _, err := range []error{metaErr, versionErr, bucketErr} {
		if !errors.Is(err, ErrShardUnavailable) || errors.Is(err, ErrRecordNotFound) {
			t.Errorf("a record not restored yet: %v", err)
		}
	}
	if _, err := s.GetObjectMeta("b", "there"); err != nil {
		t.Errorf("a record already there: %v", err)
	}
}

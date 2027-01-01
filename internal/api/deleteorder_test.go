package api

import (
	"errors"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// noLeaderDeleteStore refuses metadata deletes, as a shard with no leader
// does just after a node restart.
type noLeaderDeleteStore struct{ metadata.StoreAPI }

func (noLeaderDeleteStore) DeleteObjectMeta(string, string) error {
	return errors.New("metadata shard unavailable: shard 0 has no leader")
}

// A dashboard delete whose record delete fails keeps the object's data: it
// went first, and the object then listed with nothing behind it.
func TestConsoleDeleteKeepsTheDataWhenTheRecordDeleteFails(t *testing.T) {
	h, store := newTestAPI(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.CreateBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	n, etag, err := h.engine.PutObject("b", "k", strings.NewReader("data"), 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", Size: n, ETag: etag, LastModified: 1}); err != nil {
		t.Fatal(err)
	}
	h.store = noLeaderDeleteStore{h.store}
	if err := h.consoleDeleteObject("b", "k"); err == nil {
		t.Fatal("the delete reported success although the record stays")
	}
	if !h.engine.ObjectExists("b", "k") {
		t.Fatal("the object's data went although its record stays")
	}
}

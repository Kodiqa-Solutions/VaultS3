package scanner

import (
	"errors"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// noLeaderStore refuses metadata deletes, as a shard with no leader does.
type noLeaderStore struct{ metadata.StoreAPI }

var errNoLeader = errors.New("metadata shard unavailable: shard 0 has no leader")

func (noLeaderStore) DeleteObjectMeta(string, string) error            { return errNoLeader }
func (noLeaderStore) DeleteObjectVersion(string, string, string) error { return errNoLeader }

// A quarantine whose record delete fails keeps the original's data: removed
// first, it left an object that listed with nothing behind it.
func TestQuarantineKeepsTheDataWhenTheRecordDeleteFails(t *testing.T) {
	s, eng := newScanRig(t, infectedServer(t), false)
	putRec(t, s, eng, "plain", "virus")
	id := metadata.NewVersionID("")
	data := "versioned virus"
	n, etag, err := eng.PutObjectVersion("b", "v", id, strings.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	m := metadata.ObjectMeta{Bucket: "b", Key: "v", VersionID: id, Size: n, ETag: etag, IsLatest: true, LastModified: 1}
	if err := s.store.PutObjectVersion(m); err != nil {
		t.Fatal(err)
	}
	if err := s.store.PutObjectMeta(m); err != nil {
		t.Fatal(err)
	}
	s.store = noLeaderStore{s.store}

	s.processJob(ScanJob{Bucket: "b", Key: "plain", Size: 5})
	s.processJob(ScanJob{Bucket: "b", Key: "v", Size: n, VersionID: id, ETag: etag})

	if !eng.ObjectExists("b", "plain") {
		t.Error("the object's data went although its record stays")
	}
	if _, size, err := eng.GetObjectVersion("b", "v", id); err != nil || size != n {
		t.Errorf("the version's data went although its record stays: %d %v", size, err)
	}
}

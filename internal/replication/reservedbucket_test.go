package replication

import (
	"context"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
)

// A peer's change for a bucket named like one of the engine's own folders is
// skipped. The bucket used to be created here and the object written into the
// folder, over the packed engine's index or a volume.
func TestPullSkipsBucketsNamedLikeEngineFolders(t *testing.T) {
	local := newSite(t)
	for _, bucket := range []string{"_volumes", ".multipart", ".vaults3-replica-staging"} {
		change := ChangeEntry{Bucket: bucket, Key: "index.db", EventType: "put", SiteID: "remote", VectorClock: VectorClock{"remote": 1}, Seq: 1}
		srv := syncPeerServer(t, []ChangeEntry{change}, nil)
		w := NewBiDirectionalWorker(local.store, local.engine, config.ReplicationConfig{SiteID: "local", Peers: []config.ReplicationPeer{{Name: "p", URL: srv.URL}}})
		if err := w.applyRemoteChange(context.Background(), w.peers["p"], change); err != nil {
			t.Errorf("%s: a change that cannot apply here must be skipped, not retried for good: %v", bucket, err)
		}
		if local.store.BucketExists(bucket) {
			t.Errorf("bucket %q was created from a peer's change", bucket)
		}
		if _, ok := local.read(t, bucket, "index.db"); ok {
			t.Errorf("%s/index.db was written", bucket)
		}
	}
}

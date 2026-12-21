// Package placementtest checks how a writer reports the data it stores on a cluster.
package placementtest

import (
	"sync"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// Watch returns a placement for a writer under test, and what it has sent so far as
// "bucket/key@version". It fails the test when an object is sent before its file was
// noted or its record exists, or while a lock of its key is held.
func Watch(t *testing.T, store metadata.StoreAPI) (storage.Placement, func() []string) {
	t.Helper()
	var mu sync.Mutex
	noted := map[string]string{}
	var sent []string
	name := func(bucket, key, version string) string { return bucket + "/" + key + "@" + version }
	p := storage.Placement{
		Written: func(bucket, key, version, etag string) {
			mu.Lock()
			defer mu.Unlock()
			noted[name(bucket, key, version)] = etag
		},
		Copy: func(bucket, key, version, etag string, size int64) {
			id := name(bucket, key, version)
			var m *metadata.ObjectMeta
			var err error
			if version == "" {
				m, err = store.GetObjectMeta(bucket, key)
			} else {
				m, err = store.GetObjectVersion(bucket, key, version)
			}
			if err != nil || m.ETag != etag || m.Size != size {
				t.Errorf("%s: sent with ETag %q and %d bytes, recorded %+v (%v)", id, etag, size, m, err)
			}
			free := make(chan struct{})
			go func() {
				storage.LockCommit(bucket, key)()
				close(free)
			}()
			select {
			case <-free:
			case <-time.After(5 * time.Second):
				t.Errorf("%s: sent while its key is locked", id)
			}
			mu.Lock()
			defer mu.Unlock()
			if noted[id] != etag || etag == "" {
				t.Errorf("%s: the file was noted as %q, sent as %q", id, noted[id], etag)
			}
			sent = append(sent, id)
		},
	}
	return p, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), sent...)
	}
}

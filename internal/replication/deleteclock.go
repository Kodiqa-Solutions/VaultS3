package replication

import (
	"sync"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// DeleteClocks keeps the vector clock of an object from just before its delete
// until the delete is recorded for the other sites. The record is gone by then:
// the delete was sent with a fresh clock, looked older than the object it
// deleted, and was left to the conflict rules, which often kept the object.
type DeleteClocks struct {
	mu sync.Mutex
	m  map[string][]byte
}

func clockKey(bucket, key string) string { return bucket + "\x00" + key }

// Remember takes the record of an object about to be deleted.
func (d *DeleteClocks) Remember(m metadata.ObjectMeta) {
	if len(m.VectorClock) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil || len(d.m) > 10000 { // deletes that failed leave theirs behind
		d.m = map[string][]byte{}
	}
	d.m[clockKey(m.Bucket, m.Key)] = m.VectorClock
}

// Take returns the clock to send with the delete of a key by site.
func (d *DeleteClocks) Take(bucket, key, site string) VectorClock {
	d.mu.Lock()
	raw := d.m[clockKey(bucket, key)]
	delete(d.m, clockKey(bucket, key))
	d.mu.Unlock()
	vc := NewVectorClock()
	if len(raw) > 0 {
		if old, err := ParseVectorClock(raw); err == nil {
			vc = old.Merge(vc)
		}
	}
	vc.Increment(site)
	return vc
}

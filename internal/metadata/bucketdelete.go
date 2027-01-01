package metadata

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// A bucket delete against writes through other nodes of a cluster.
//
// A bucket delete checks that the bucket is empty and then removes it, and a
// PUT through another node checks that the bucket exists and then commits its
// record. Neither pair is one step, so a PUT could commit its record after the
// delete's emptiness check, be answered 200, and then lose its object with the
// bucket, or leave the record behind for a bucket created later under the
// same name.
//
// Without sharding the bucket record and the object records share one Raft log,
// and the state machine refuses an object record for a bucket that no longer
// exists (ErrNoSuchBucket). The PUT then fails instead of being acknowledged.
//
// With sharded metadata the object records live in a shard group that knows
// nothing of buckets. There the shard's state machine notes when a bucket delete
// found the bucket empty (bucket_delete_checks), and an object record committed
// after that note, within BucketDeleteRaceWindow, is still applied but answered
// with ErrBucketDeleteInFlight. The writer then asks the control group how the
// delete ended (ShardedStore.settleBucketDelete) before it reports success.

// bucketDeleteChecksBucket holds, in a metadata shard, the log time at which a
// bucket delete last found each bucket empty. Only the shard's state machine
// writes it, from the Raft log, so every member holds the same notes.
var bucketDeleteChecksBucket = []byte("bucket_delete_checks")

// ErrNoSuchBucket refuses an object record for a bucket that does not exist.
var ErrNoSuchBucket = errors.New("no such bucket")

// IsNoSuchBucket reports ErrNoSuchBucket, also when it comes back as text from
// the cluster leader a write was forwarded to.
func IsNoSuchBucket(err error) bool {
	return err != nil && (errors.Is(err, ErrNoSuchBucket) || strings.Contains(err.Error(), ErrNoSuchBucket.Error()))
}

// ErrBucketDeleteInFlight answers an object record a metadata shard applied
// shortly after a bucket delete found the bucket empty. The record IS stored;
// the answer only tells the writer to find out whether the bucket still exists.
var ErrBucketDeleteInFlight = errors.New("bucket delete in flight")

// BucketDeleteRaceWindow is how long after a bucket delete found a bucket empty
// a shard flags the bucket's new records. A delete removes the bucket record
// right after that check, so this only has to outlast one slow commit.
const BucketDeleteRaceWindow = 60 * time.Second

const (
	bucketDeleteInFlightSince = " since "
	bucketDeleteInFlightOf    = " of bucket created "
)

// bucketDeleteInFlightErr carries the time of the emptiness check and, when the
// delete named it, the creation time of the bucket it checked. The writer
// compares that with the bucket it then finds.
func bucketDeleteInFlightErr(bucket string, since, created int64) error {
	if created != 0 {
		return fmt.Errorf("%w%s%d%s%d: %s", ErrBucketDeleteInFlight, bucketDeleteInFlightSince, since, bucketDeleteInFlightOf, created, bucket)
	}
	return fmt.Errorf("%w%s%d: %s", ErrBucketDeleteInFlight, bucketDeleteInFlightSince, since, bucket)
}

// BucketDeleteInFlightSince reports an ErrBucketDeleteInFlight answer, also as
// text from a shard leader, with the time of the emptiness check it names.
func BucketDeleteInFlightSince(err error) (since int64, ok bool) {
	since, _, ok = BucketDeleteInFlight(err)
	return since, ok
}

// BucketDeleteInFlight is BucketDeleteInFlightSince that also returns the
// creation time of the bucket the delete checked, or 0 when the answer does not
// name it (the delete came from a node without it).
func BucketDeleteInFlight(err error) (since, created int64, ok bool) {
	if err == nil {
		return 0, 0, false
	}
	msg := err.Error()
	i := strings.Index(msg, ErrBucketDeleteInFlight.Error()+bucketDeleteInFlightSince)
	if i < 0 {
		return 0, 0, false
	}
	rest := msg[i+len(ErrBucketDeleteInFlight.Error())+len(bucketDeleteInFlightSince):]
	if _, err := fmt.Sscanf(rest, "%d", &since); err != nil {
		return 0, 0, true // flagged all the same; a zero time is older than any bucket
	}
	if j := strings.Index(rest, bucketDeleteInFlightOf); j >= 0 {
		if _, err := fmt.Sscanf(rest[j+len(bucketDeleteInFlightOf):], "%d", &created); err != nil {
			created = 0
		}
	}
	return since, created, true
}

// DeleteEmptyBucketObjectMetaAt is DeleteEmptyBucketObjectMeta as a metadata
// shard applies it: when the bucket is found empty it also notes at, the log
// time of the command, and created, the creation time of the bucket the delete
// checked (0 when the proposer did not send it), so records committed after it
// can be flagged.
func (s *Store) DeleteEmptyBucketObjectMetaAt(bucket string, at time.Time, created int64) error {
	markAt := at.UnixNano()
	if markAt == 0 {
		markAt = 1
	}
	return s.deleteBucketObjectMeta(bucket, true, markAt, created)
}

// markBucketDeleteCheckedTx notes the emptiness check and drops notes too old
// to flag anything. Both are decided by the log alone, so every member of the
// shard keeps the same notes. A note is the check's log time, followed by the
// checked bucket's creation time when the delete named it; a note of 8 bytes
// (from a node without that) is read as naming no bucket.
func markBucketDeleteCheckedTx(tx *bolt.Tx, bucket string, at, created int64) error {
	b, err := tx.CreateBucketIfNotExists(bucketDeleteChecksBucket)
	if err != nil {
		return err
	}
	var stale [][]byte
	c := b.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		if len(v) >= 8 && at-int64(binary.BigEndian.Uint64(v[:8])) > int64(BucketDeleteRaceWindow) {
			stale = append(stale, append([]byte(nil), k...))
		}
	}
	for _, k := range stale {
		if err := b.Delete(k); err != nil {
			return err
		}
	}
	v := make([]byte, 8, 16)
	binary.BigEndian.PutUint64(v, uint64(at))
	if created != 0 {
		v = binary.BigEndian.AppendUint64(v, uint64(created))
	}
	return b.Put([]byte(bucket), v)
}

// BucketDeleteRecordCheck reports whether an object record of bucket committed
// at the log time at has to be flagged with ErrBucketDeleteInFlight, and
// returns that error. A record committed before the note in time but after it
// in the log (a leader change onto a slower clock) is flagged too: the log
// order is what counts.
func (s *Store) BucketDeleteRecordCheck(bucket string, at time.Time) error {
	var since, created int64
	s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketDeleteChecksBucket)
		if b == nil {
			return nil
		}
		if v := b.Get([]byte(bucket)); len(v) >= 8 {
			since = int64(binary.BigEndian.Uint64(v[:8]))
			if len(v) >= 16 {
				created = int64(binary.BigEndian.Uint64(v[8:16]))
			}
		}
		return nil
	})
	if since == 0 || at.UnixNano()-since > int64(BucketDeleteRaceWindow) {
		return nil
	}
	return bucketDeleteInFlightErr(bucket, since, created)
}

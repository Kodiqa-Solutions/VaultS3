package metadata

import (
	"testing"
	"time"
)

// A delete check names the bucket it found empty by its creation time, and
// the flag on a later record carries it. A check from an older proposer names
// none, and its flag still parses, with 0 for the bucket.
func TestBucketDeleteCheckNamesTheBucket(t *testing.T) {
	s := newTestStore(t)
	t0 := time.Unix(1_800_000_000, 0)
	created := t0.Add(-time.Hour).UnixNano()
	if err := s.DeleteEmptyBucketObjectMetaAt("named", t0, created); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEmptyBucketObjectMetaAt("old", t0, 0); err != nil {
		t.Fatal(err)
	}
	since, got, ok := BucketDeleteInFlight(s.BucketDeleteRecordCheck("named", t0.Add(time.Second)))
	if !ok || since != t0.UnixNano() || got != created {
		t.Errorf("named check: since %d created %d flagged %v, want %d %d true", since, got, ok, t0.UnixNano(), created)
	}
	since, got, ok = BucketDeleteInFlight(s.BucketDeleteRecordCheck("old", t0.Add(time.Second)))
	if !ok || since != t0.UnixNano() || got != 0 {
		t.Errorf("unnamed check: since %d created %d flagged %v, want %d 0 true", since, got, ok, t0.UnixNano())
	}
	// The older reader of the flag still gets the time.
	if since, ok := BucketDeleteInFlightSince(s.BucketDeleteRecordCheck("named", t0.Add(time.Second))); !ok || since != t0.UnixNano() {
		t.Errorf("BucketDeleteInFlightSince: %d %v", since, ok)
	}
	// Notes of either length expire after the race window.
	late := t0.Add(BucketDeleteRaceWindow + 2*time.Second)
	if err := s.DeleteEmptyBucketObjectMetaAt("other", late, 1); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"named", "old"} {
		if err := s.BucketDeleteRecordCheck(b, late); err != nil {
			t.Errorf("%s after the window: %v", b, err)
		}
	}
}

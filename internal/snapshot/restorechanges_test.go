package snapshot

import (
	"fmt"
	"sort"
	"testing"
)

// A restore re-points keys and writes delete markers straight into metadata.
// Replication was never told, so the other sites kept the newer versions and
// the keys the restore hid. Each change now goes to the change hook.
func TestRestoreTellsReplicationWhatChanged(t *testing.T) {
	store := newStore(t)
	versionedBucket(t, store, "b")
	m := NewManager(store)
	var got []string
	m.SetChangeFunc(func(eventType, bucket, key string, size int64, etag, versionID string) {
		got = append(got, fmt.Sprintf("%s %s/%s %s", eventType, bucket, key, versionID))
	})
	putVer(t, store, "b", "same", "v1", "e1")
	putVer(t, store, "b", "changed", "v2", "e2")
	snap, err := m.Create("b", "before")
	if err != nil {
		t.Fatal(err)
	}
	putVer(t, store, "b", "changed", "v3", "e3")
	putVer(t, store, "b", "added", "v4", "e4")

	if _, err := m.Restore("b", snap.ID); err != nil {
		t.Fatal(err)
	}
	marker, err := store.GetObjectMeta("b", "added")
	if err != nil || !marker.DeleteMarker {
		t.Fatalf("added: %+v %v, want a delete marker", marker, err)
	}
	want := []string{
		"s3:ObjectCreated:Put b/changed v2",
		"s3:ObjectRemoved:Delete b/added " + marker.VersionID,
	}
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("changes told = %q, want %q (an unchanged key is not resent)", got, want)
	}
}

package lifecycle

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// Expiration leaves an object written while versioning is Enabled alone, as
// in 5.0.24: rules stored before never acted on such objects, and acting now
// would hide whole buckets behind delete markers right after an upgrade. The
// rule is reported, once per bucket and rule, so it does not look as if it
// worked.
func TestExpiryOfAVersionedCurrentObjectIsSkippedAndReported(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	w, g, eng := newGuardedWorker(t, "Enabled")
	g.Store.PutLifecycleRule("b", metadata.LifecycleRule{ID: "expire-old", Status: "Enabled", ExpirationDays: 1})
	var vs []metadata.ObjectMeta
	for _, k := range []string{"k1", "k2"} {
		v := metadata.ObjectMeta{Bucket: "b", Key: k, VersionID: metadata.NewVersionID(""), ETag: "e", LastModified: old, IsLatest: true}
		if err := g.Store.PutObjectVersion(v); err != nil {
			t.Fatal(err)
		}
		if err := g.Store.PutObjectMeta(v); err != nil {
			t.Fatal(err)
		}
		vs = append(vs, v)
	}
	w.scan()
	w.scan()
	if len(eng.deleted) != 0 {
		t.Fatalf("data of a versioned object was destroyed: %v", eng.deleted)
	}
	for _, v := range vs {
		cur, err := g.Store.GetObjectMeta("b", v.Key)
		if err != nil || cur.DeleteMarker || cur.VersionID != v.VersionID {
			t.Errorf("%s: the current version was expired (meta %+v, err %v)", v.Key, cur, err)
		}
	}
	out := logs.String()
	if n := strings.Count(out, "Expiration does not apply to versioned objects"); n != 1 {
		t.Fatalf("%d warnings, want 1 for the bucket and rule:\n%s", n, out)
	}
	for _, want := range []string{"bucket=b", "rule=expire-old", "expiration_days=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("warning lacks %s: %s", want, out)
		}
	}
}

// Versioning turned on while a scan runs: the scan read the bucket as
// unversioned, and expiring with that state destroyed an object S3 keeps as
// the null version. The state is read again before acting, and a change
// leaves the object for the next run.
func TestExpiryRereadsVersioningTurnedOnDuringTheScan(t *testing.T) {
	w, g, eng := newGuardedWorker(t, "")
	g.Store.PutLifecycleRule("b", metadata.LifecycleRule{Status: "Enabled", ExpirationDays: 1})
	g.Store.PutObjectMeta(metadata.ObjectMeta{Bucket: "b", Key: "k", ETag: "e", LastModified: old})
	g.beforeVisit = func() {
		if err := g.Store.SetBucketVersioning("b", "Enabled"); err != nil {
			t.Fatal(err)
		}
	}
	w.scan()
	if len(eng.deleted) != 0 {
		t.Fatalf("object destroyed after versioning was turned on: %v", eng.deleted)
	}
	if m, err := g.Store.GetObjectMeta("b", "k"); err != nil || m.ETag != "e" || m.DeleteMarker {
		t.Fatalf("object's record lost (meta %+v, err %v)", m, err)
	}
	// The next run sees Enabled and keeps it as the null version.
	g.beforeVisit = nil
	w.scan()
	if len(eng.deleted) != 0 {
		t.Fatalf("second run destroyed data: %v", eng.deleted)
	}
	if v, err := g.Store.GetObjectVersion("b", "k", "null"); err != nil || v.ETag != "e" {
		t.Fatalf("object not kept as the null version (v %+v, err %v)", v, err)
	}
}

// Expiration and NoncurrentVersionExpiration in one rule, versioning
// Suspended: the version that Expiration just hid behind a null delete marker
// became noncurrent now, so the noncurrent rule must not destroy it in the
// same pass. Its age used to be counted from its own write time, so the data
// was gone at once.
func TestExpiredVersionIsNotDestroyedAsNoncurrentInTheSamePass(t *testing.T) {
	w, g, eng := newGuardedWorker(t, "Suspended") // Expiration 1 day + noncurrent 1 day
	v := metadata.ObjectMeta{Bucket: "b", Key: "k", VersionID: metadata.NewVersionID(""), ETag: "e", LastModified: old, IsLatest: true}
	if err := g.Store.PutObjectVersion(v); err != nil {
		t.Fatal(err)
	}
	if err := g.Store.PutObjectMeta(v); err != nil {
		t.Fatal(err)
	}
	w.scan()
	if len(eng.deleted) != 0 {
		t.Fatalf("data destroyed in the pass that expired it: %v", eng.deleted)
	}
	if _, err := g.Store.GetObjectVersion("b", "k", v.VersionID); err != nil {
		t.Fatalf("version destroyed in the pass that made it noncurrent: %v", err)
	}
	if cur, err := g.Store.GetObjectMeta("b", "k"); err != nil || !cur.DeleteMarker {
		t.Fatalf("latest is not a delete marker: %+v %v", cur, err)
	}
}

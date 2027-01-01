package s3

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// Object Lock needs versioning. A lock bucket whose versioning was suspended
// replaced null versions in place and let a plain DELETE destroy unlocked
// objects, so S3 refuses the change with InvalidBucketState.
func TestVersioningSuspendRefusedOnLockBucket(t *testing.T) {
	store, err := metadata.NewStore(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	h := &BucketHandler{store: store}
	for _, b := range []string{"locked", "plain"} {
		if err := store.CreateBucket(b); err != nil {
			t.Fatal(err)
		}
		if err := store.SetBucketVersioning(b, "Enabled"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetBucketObjectLockEnabled("locked", true); err != nil {
		t.Fatal(err)
	}
	put := func(bucket, status string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		body := `<VersioningConfiguration><Status>` + status + `</Status></VersioningConfiguration>`
		h.PutBucketVersioning(rec, httptest.NewRequest("PUT", "/"+bucket+"?versioning", strings.NewReader(body)), bucket)
		return rec
	}
	if rec := put("locked", "Suspended"); rec.Code != 409 || !strings.Contains(rec.Body.String(), "InvalidBucketState") {
		t.Fatalf("suspend on a lock bucket: %d %s, want 409 InvalidBucketState", rec.Code, rec.Body.String())
	}
	if v, _ := store.GetBucketVersioning("locked"); v != "Enabled" {
		t.Fatalf("lock bucket versioning is %q, want Enabled", v)
	}
	// Enabling again stays allowed, and buckets without a lock can suspend.
	if rec := put("locked", "Enabled"); rec.Code != 200 {
		t.Fatalf("enable on a lock bucket: %d", rec.Code)
	}
	if rec := put("plain", "Suspended"); rec.Code != 200 {
		t.Fatalf("suspend on a plain bucket: %d", rec.Code)
	}
}

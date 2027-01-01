package api

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// The dashboard refuses to suspend versioning on an Object Lock bucket, as the
// S3 API does: a suspended lock bucket let a plain delete destroy unlocked
// objects the owner had asked to keep.
func TestDashboardVersioningSuspendRefusedOnLockBucket(t *testing.T) {
	store, err := metadata.NewStore(filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	h := &APIHandler{store: store}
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
	put := func(bucket, status string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("PUT", "/api/v1/buckets/"+bucket+"/versioning", strings.NewReader(`{"versioning":"`+status+`"}`))
		req.Header.Set("Content-Type", "application/json")
		h.handlePutBucketVersioning(rec, req, bucket)
		return rec.Code
	}
	if c := put("locked", "Suspended"); c != 409 {
		t.Fatalf("suspend on a lock bucket: %d, want 409", c)
	}
	if v, _ := store.GetBucketVersioning("locked"); v != "Enabled" {
		t.Fatalf("lock bucket versioning is %q, want Enabled", v)
	}
	if c := put("locked", "Enabled"); c != 200 {
		t.Fatalf("enable on a lock bucket: %d", c)
	}
	if c := put("plain", "Suspended"); c != 200 {
		t.Fatalf("suspend on a plain bucket: %d", c)
	}
}

package s3

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// A retention or a legal hold on a delete marker made the marker undeletable,
// so the object could never be undeleted. S3 refuses both; turning a hold off
// and removing a retention stay allowed so a marker locked by an older
// release can still be freed.
func TestLockRefusedOnDeleteMarker(t *testing.T) {
	h, store := newVersionPagingHandler(t)
	const bucket, key = "lk", "obj"
	if err := store.CreateBucket(bucket); err != nil {
		t.Fatal(err)
	}
	if err := store.SetBucketVersioning(bucket, "Enabled"); err != nil {
		t.Fatal(err)
	}
	ids := putTestVersions(t, h, store, bucket, key, 1)
	marker := metadata.ObjectMeta{Bucket: bucket, Key: key, VersionID: h.nextVersionID(bucket, key), IsLatest: true, DeleteMarker: true, LastModified: 300}
	if err := store.PutObjectVersion(marker); err != nil {
		t.Fatal(err)
	}
	if err := store.PutObjectMeta(marker); err != nil {
		t.Fatal(err)
	}

	hold := func(q, status string) int {
		rec := httptest.NewRecorder()
		body := `<LegalHold><Status>` + status + `</Status></LegalHold>`
		h.PutObjectLegalHold(rec, httptest.NewRequest("PUT", "/"+bucket+"/"+key+"?legal-hold"+q, strings.NewReader(body)), bucket, key)
		return rec.Code
	}
	retain := func(q, body string) int {
		rec := httptest.NewRecorder()
		h.PutObjectRetention(rec, httptest.NewRequest("PUT", "/"+bucket+"/"+key+"?retention"+q, strings.NewReader(body)), bucket, key)
		return rec.Code
	}
	compliance := `<Retention><Mode>COMPLIANCE</Mode><RetainUntilDate>2099-01-01T00:00:00Z</RetainUntilDate></Retention>`

	if c := hold("&versionId="+marker.VersionID, "ON"); c != 405 {
		t.Errorf("legal hold ON on the marker by version id: %d, want 405", c)
	}
	if c := hold("", "ON"); c != 404 {
		t.Errorf("legal hold ON with a marker as latest: %d, want 404", c)
	}
	if c := retain("&versionId="+marker.VersionID, compliance); c != 405 {
		t.Errorf("retention on the marker by version id: %d, want 405", c)
	}
	if c := retain("", compliance); c != 404 {
		t.Errorf("retention with a marker as latest: %d, want 404", c)
	}
	m, err := store.GetObjectVersion(bucket, key, marker.VersionID)
	if err != nil {
		t.Fatal(err)
	}
	if m.LegalHold || m.RetentionMode != "" {
		t.Fatalf("marker was locked: hold %v, retention %q", m.LegalHold, m.RetentionMode)
	}

	// Turning a hold off and removing a retention still work on a marker.
	if c := hold("&versionId="+marker.VersionID, "OFF"); c != 200 {
		t.Errorf("legal hold OFF on the marker: %d, want 200", c)
	}
	if c := retain("&versionId="+marker.VersionID, `<Retention></Retention>`); c != 200 {
		t.Errorf("removing retention on the marker: %d, want 200", c)
	}
	// The real version underneath can still be locked.
	if c := hold("&versionId="+ids[0], "ON"); c != 200 {
		t.Errorf("legal hold ON on the object version: %d, want 200", c)
	}
	if c := retain("&versionId="+ids[0], compliance); c != 200 {
		t.Errorf("retention on the object version: %d, want 200", c)
	}
}

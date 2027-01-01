package metadata

import "testing"

// The bucket delete commands check emptiness themselves, so a PUT committed
// through another node after the requesting node's check is neither wiped nor
// left under a bucket that no longer exists. Every node applying the commands
// reaches the same answer.
func TestBucketDeleteRefusesARecordWrittenAfterTheCheck(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutObjectMeta(ObjectMeta{Bucket: "b", Key: "k", Size: 3, ETag: `"e"`}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEmptyBucketObjectMeta("b"); !IsBucketNotEmpty(err) {
		t.Errorf("DeleteEmptyBucketObjectMeta on a bucket holding an object: %v", err)
	}
	if err := s.DeleteBucket("b"); !IsBucketNotEmpty(err) {
		t.Errorf("DeleteBucket on a bucket holding an object: %v", err)
	}
	if m, err := s.GetObjectMeta("b", "k"); err != nil || m == nil {
		t.Fatalf("the object's record is gone: %v", err)
	}
	if !s.BucketExists("b") {
		t.Fatal("the bucket is gone")
	}

	// A version alone keeps the bucket too.
	if err := s.CreateBucket("v"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutObjectVersion(ObjectMeta{Bucket: "v", Key: "k", VersionID: "1", Size: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBucket("v"); !IsBucketNotEmpty(err) {
		t.Errorf("DeleteBucket on a bucket holding a version: %v", err)
	}
}

// What an empty bucket can still hold, an unversioned delete marker kept for
// active-active, is cleared as before and the bucket deleted.
func TestBucketDeleteStillClearsDeleteMarkers(t *testing.T) {
	s := newTestStore(t)
	if err := s.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutObjectMeta(ObjectMeta{Bucket: "b", Key: "k", DeleteMarker: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEmptyBucketObjectMeta("b"); err != nil {
		t.Fatalf("DeleteEmptyBucketObjectMeta: %v", err)
	}
	if err := s.DeleteBucket("b"); err != nil {
		t.Fatalf("DeleteBucket: %v", err)
	}
}

// A record left under a deleted bucket name is not inherited by a bucket
// created later under it.
func TestCreateBucketStartsEmpty(t *testing.T) {
	s := newTestStore(t)
	// As a write committed after its bucket was deleted leaves them.
	if err := s.PutObjectMeta(ObjectMeta{Bucket: "b", Key: "k", Size: 3, ETag: `"e"`}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutObjectVersion(ObjectMeta{Bucket: "b", Key: "k", VersionID: "1", Size: 3}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if m, err := s.GetObjectMeta("b", "k"); err == nil && m != nil {
		t.Error("the new bucket holds the old object")
	}
	if has, err := BucketHasData(s, "b"); err != nil || has {
		t.Errorf("the new bucket is not empty: %v %v", has, err)
	}
	if st, ok, _ := s.BucketStats("b"); ok && (st.Count != 0 || st.Size != 0) {
		t.Errorf("the new bucket counts the old object: %+v", st)
	}
	// Another bucket whose name starts the same is untouched.
	if err := s.PutObjectMeta(ObjectMeta{Bucket: "bb", Key: "k", Size: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBucket("bb2"); err != nil {
		t.Fatal(err)
	}
	if m, err := s.GetObjectMeta("bb", "k"); err != nil || m == nil {
		t.Errorf("creating another bucket removed a record of bucket bb: %v", err)
	}
}

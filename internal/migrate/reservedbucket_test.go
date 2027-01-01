package migrate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// A source bucket named like one of the engine's own folders is refused: its
// objects were written into that folder, a key "index.db" in "_volumes" over
// the index of every packed object. The refusal comes from Start, as a request
// error naming the bucket (400 on the API), before any job runs. It used to
// come from inside the job, after a 202.
func TestMigrationRefusesBucketsNamedLikeEngineFolders(t *testing.T) {
	for _, bucket := range []string{"_volumes", ".multipart"} {
		endpoint := stubS3(t, map[string][]byte{bucket + "/index.db": []byte("not an index")})
		store, eng := newLocal(t)
		m := NewManager(store, eng)
		m.AllowPrivateSources(true) // httptest listens on loopback
		_, err := m.Start(StartConfig{Endpoint: endpoint, AccessKey: "k", SecretKey: "s"})
		var re *RequestError
		if !errors.As(err, &re) || !strings.Contains(re.Msg, bucket) {
			t.Errorf("%s: Start returned %v, want a request error naming the bucket", bucket, err)
		}
		if len(m.ListJobs()) != 0 {
			t.Errorf("%s: a job was created for a refused migration", bucket)
		}
		if store.BucketExists(bucket) {
			t.Errorf("bucket %q was created", bucket)
		}
		fs := eng.(*storage.FileSystem)
		if _, err := os.Stat(filepath.Join(fs.DataDir(), bucket, "index.db")); err == nil {
			t.Errorf("%s/index.db was written into the engine's folder", bucket)
		}
	}
}

// With an explicit list, a bad name anywhere in it is refused up front. The
// job used to start, fail at the bad bucket and never copy the valid buckets
// after it, while the API had already answered 202.
func TestMigrationRefusesAnUnusableBucketBeforeStarting(t *testing.T) {
	endpoint := stubS3(t, map[string][]byte{
		"good/a.txt":  []byte("a"),
		"_logs/b.txt": []byte("b"),
		"later/c.txt": []byte("c"),
	})
	store, eng := newLocal(t)
	m := NewManager(store, eng)
	m.AllowPrivateSources(true) // httptest listens on loopback
	_, err := m.Start(StartConfig{Endpoint: endpoint, AccessKey: "k", SecretKey: "s", Buckets: []string{"good", "_logs", "later"}})
	var re *RequestError
	if !errors.As(err, &re) || !strings.Contains(re.Msg, `"_logs"`) {
		t.Fatalf("Start returned %v, want a request error naming _logs", err)
	}
	if len(m.ListJobs()) != 0 || store.BucketExists("good") {
		t.Fatal("a refused migration still started copying")
	}

	// Leaving the bad bucket out, every other bucket migrates.
	id, err := m.Start(StartConfig{Endpoint: endpoint, AccessKey: "k", SecretKey: "s", Buckets: []string{"good", "later"}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if job := waitDone(t, m, id); job.Status != "completed" || job.Copied != 2 {
		t.Fatalf("status=%s copied=%d err=%q, want completed with 2", job.Status, job.Copied, job.Error)
	}
	for _, b := range []string{"good", "later"} {
		if !store.BucketExists(b) {
			t.Errorf("bucket %q was not migrated", b)
		}
	}
}

func TestReservedBucketNames(t *testing.T) {
	for _, name := range []string{"_volumes", ".multipart", ".vaults3-replica-staging", ".erasure-spill", "_x"} {
		if !storage.IsReservedBucketName(name) {
			t.Errorf("%q is not reserved", name)
		}
	}
	for _, name := range []string{"photos", "a.b", "a_b", "my-bucket"} {
		if storage.IsReservedBucketName(name) {
			t.Errorf("%q is reserved", name)
		}
	}
}

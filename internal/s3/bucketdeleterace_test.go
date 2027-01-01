package s3

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// A PUT whose body was still arriving when its bucket was deleted must not land
// in the bucket afterwards: its record and file outlived the bucket, and a
// bucket created later under the same name served the old object.
func TestPutFinishingAfterBucketDeleteLeavesNothing(t *testing.T) {
	env := newPreVersionEnv(t)
	if resp := doSigned(t, http.MethodPut, env.url+"/gone", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("create bucket: %d", resp.StatusCode)
	}
	body := bytes.Repeat([]byte("x"), 1<<20)
	req, _ := http.NewRequest(http.MethodPut, env.url+"/gone/obj", nil)
	req.Header.Set("Content-Length", "1048576")
	signV4Request(req, testAccessKey, testSecretKey, body)
	pr, pw := io.Pipe()
	req.Body = pr
	req.ContentLength = int64(len(body))
	putDone := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			putDone <- -1
			return
		}
		resp.Body.Close()
		putDone <- resp.StatusCode
	}()
	// Once this returns, the server is reading the body.
	if _, err := pw.Write(body[:1<<19]); err != nil {
		t.Fatal(err)
	}

	if resp := doSigned(t, http.MethodDelete, env.url+"/gone", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete bucket: %d", resp.StatusCode)
	}
	if _, err := pw.Write(body[1<<19:]); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	code := <-putDone
	if code == http.StatusOK {
		t.Errorf("a PUT into a deleted bucket was answered 200")
	}
	if m, err := env.store.GetObjectMeta("gone", "obj"); err == nil && m != nil {
		t.Errorf("the PUT left a record under the deleted bucket")
	}
	if resp := doSigned(t, http.MethodPut, env.url+"/gone", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("create the bucket again: %d", resp.StatusCode)
	}
	resp := doSigned(t, http.MethodGet, env.url+"/gone/obj", nil)
	resp.Body.Close() // the server would wait for a 1 MiB body nobody reads
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a bucket created again under the name served the old object: GET %d", resp.StatusCode)
	}
}

// A bucket delete that starts while a write is committing in the bucket waits
// for it, and then finds the bucket not empty. It used to check, find nothing
// yet, and wipe the object its client was told was stored.
func TestBucketDeleteWaitsForACommittingWrite(t *testing.T) {
	env := newPreVersionEnv(t)
	if resp := doSigned(t, http.MethodPut, env.url+"/busy", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("create bucket: %d", resp.StatusCode)
	}
	// Stands for an upload between putting its data in place and its record.
	unlock := storage.LockCommit("busy", "obj")
	delDone := make(chan int, 1)
	go func() { delDone <- doSigned(t, http.MethodDelete, env.url+"/busy", nil).StatusCode }()
	select {
	case code := <-delDone:
		unlock()
		t.Fatalf("the bucket delete did not wait for the write committing in it: %d", code)
	case <-time.After(100 * time.Millisecond):
	}
	if err := env.store.PutObjectMeta(metadata.ObjectMeta{Bucket: "busy", Key: "obj", Size: 1, ETag: `"e"`}); err != nil {
		t.Fatal(err)
	}
	unlock()
	if code := <-delDone; code != http.StatusConflict {
		t.Errorf("delete of a bucket holding an object: %d, want 409", code)
	}
	if m, err := env.store.GetObjectMeta("busy", "obj"); err != nil || m == nil {
		t.Errorf("the object's record is gone: %v", err)
	}
}

// Writes that keep committing make a bucket delete give up with 409 rather
// than wait on.
func TestBucketDeleteGivesUpOnABusyBucket(t *testing.T) {
	old := bucketDeletePatience
	bucketDeletePatience = 50 * time.Millisecond
	t.Cleanup(func() { bucketDeletePatience = old })
	env := newPreVersionEnv(t)
	if resp := doSigned(t, http.MethodPut, env.url+"/busy2", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("create bucket: %d", resp.StatusCode)
	}
	unlock := storage.LockCommit("busy2", "obj")
	defer unlock()
	if code := doSigned(t, http.MethodDelete, env.url+"/busy2", nil).StatusCode; code != http.StatusConflict {
		t.Errorf("delete while a write is committing: %d, want 409", code)
	}
	if !env.store.BucketExists("busy2") {
		t.Error("the bucket was deleted")
	}
}

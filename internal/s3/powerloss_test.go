package s3

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/durable/crashtest"
)

// A part answered 200 is listed as stored, so its name, and that of the
// upload's directory, have to survive a power loss (issue #66).
func TestUploadedPartSurvivesAPowerLoss(t *testing.T) {
	disk := crashtest.Watch(t)
	_, store, engine, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	id := startUpload(t, ts, "b", "big.bin")
	dir := filepath.Join(engine.DataDir(), ".multipart", id)
	if lost := disk.Lost(engine.DataDir(), dir); lost != "" {
		t.Fatalf("upload started, but a power loss drops %s", lost)
	}
	resp := doSigned(t, http.MethodPut, ts.URL+"/b/big.bin?partNumber=1&uploadId="+id, []byte("part one"))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("part: %d", resp.StatusCode)
	}
	if lost := disk.Lost(engine.DataDir(), filepath.Join(dir, "part-00001")); lost != "" {
		t.Fatalf("part acknowledged, but a power loss drops %s", lost)
	}
}

// An upload that could not be started is not listed: the client got no ID to
// abort it with, and every retry would leave another one.
func TestFailedUploadStartLeavesNothing(t *testing.T) {
	disk := crashtest.Watch(t)
	_, store, engine, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(engine.DataDir(), ".multipart")
	disk.Fail = func(dir string) error {
		if dir == staging {
			return errors.New("disk error")
		}
		return nil
	}
	resp := doSigned(t, http.MethodPost, ts.URL+"/b/k?uploads", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ups, err := store.ListMultipartUploads("b"); err != nil || len(ups) != 0 {
		t.Errorf("uploads listed: %v %v", ups, err)
	}
	if left, _ := os.ReadDir(staging); len(left) != 0 {
		t.Errorf("folders left: %v", left)
	}
}

// Uploading a part again and failing leaves the part that was there, as the
// upload's record says.
func TestFailedPartSyncKeepsTheEarlierPart(t *testing.T) {
	disk := crashtest.Watch(t)
	_, store, engine, ts := newObjTestServer(t)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	id := startUpload(t, ts, "b", "k")
	url := ts.URL + "/b/k?partNumber=1&uploadId=" + id
	put := func(body string) int {
		resp := doSigned(t, http.MethodPut, url, []byte(body))
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	dir := filepath.Join(engine.DataDir(), ".multipart", id)
	check := func(want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, "part-00001"))
		if err != nil || string(got) != want {
			t.Fatalf("part holds %q (%v), want %q", got, err, want)
		}
		if left, _ := os.ReadDir(dir); len(left) != 1 {
			t.Fatalf("files left behind: %v", left)
		}
	}
	if put("first") != http.StatusOK {
		t.Fatal("first upload failed")
	}
	disk.Fail = func(d string) error {
		if d == dir {
			return errors.New("disk error")
		}
		return nil
	}
	if code := put("second"); code != http.StatusInternalServerError {
		t.Fatalf("status %d", code)
	}
	check("first")
	disk.Fail = nil
	if put("third") != http.StatusOK {
		t.Fatal("third upload failed")
	}
	check("third")
}

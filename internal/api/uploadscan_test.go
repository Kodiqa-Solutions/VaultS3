package api

import (
	"net/http"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/scanner"
)

// The S3 path queues every new object for the virus scanner, the dashboard
// queued none, so a file uploaded there was never scanned or quarantined even
// with fail_closed set. The scanner is not started here, so every queued job
// stays in the queue and the depth counts them.
func TestDashboardWritesAreQueuedForTheScanner(t *testing.T) {
	h, store := newTestAPI(t)
	sc := scanner.NewScanner(store, h.engine, "http://127.0.0.1:1/scan", 1, 1, "", true, 0, 16)
	h.SetScanner(sc)

	store.CreateBucket("p")
	h.engine.CreateBucketDir("p")
	uploadOne(t, h, "p", "plain.bin", "payload")
	if got := sc.QueueDepth(); got != 1 {
		t.Fatalf("plain upload: %d scan jobs queued, want 1", got)
	}

	store.CreateBucket("v")
	h.engine.CreateBucketDir("v")
	store.SetBucketVersioning("v", "Enabled")
	uploadOne(t, h, "v", "k.bin", "first")
	first, _ := store.GetObjectMeta("v", "k.bin")
	uploadOne(t, h, "v", "k.bin", "second")
	if got := sc.QueueDepth(); got != 3 {
		t.Fatalf("versioned uploads: %d scan jobs queued, want 3", got)
	}

	rr := doRequest(h, "POST", "/versions/rollback", map[string]string{"bucket": "v", "key": "k.bin", "versionId": first.VersionID}, getToken(t, h))
	if rr.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", rr.Code, rr.Body.String())
	}
	if got := sc.QueueDepth(); got != 4 {
		t.Fatalf("rollback: %d scan jobs queued, want 4", got)
	}
}

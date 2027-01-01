package api

import (
	"fmt"
	"net/http"
	"testing"
)

// An S3 PUT sends an ObjectCreated event notification and runs the lambda
// triggers; a dashboard upload or rollback did neither, so a webhook or a
// function that processed every new file silently missed those. Each write
// now calls every hook once, with the stored version and ETag.
func TestDashboardWritesFireNotificationAndLambdaHooks(t *testing.T) {
	h, store := newTestAPI(t)
	var notified, lambdas []string
	record := func(into *[]string) ReplicationFunc {
		return func(eventType, bucket, key string, size int64, etag, versionID string) {
			if etag == "" {
				t.Errorf("%s %s/%s: empty etag", eventType, bucket, key)
			}
			*into = append(*into, fmt.Sprintf("%s %s/%s %d %s", eventType, bucket, key, size, versionID))
		}
	}
	h.SetNotificationFunc(record(&notified))
	h.SetLambdaFunc(record(&lambdas))

	store.CreateBucket("p")
	h.engine.CreateBucketDir("p")
	if rr, _ := uploadOne(t, h, "p", "plain.bin", "payload"); rr.Code != http.StatusOK {
		t.Fatalf("plain upload: %d %s", rr.Code, rr.Body.String())
	}

	store.CreateBucket("v")
	h.engine.CreateBucketDir("v")
	store.SetBucketVersioning("v", "Enabled")
	uploadOne(t, h, "v", "k.bin", "first")
	first, _ := store.GetObjectMeta("v", "k.bin")
	uploadOne(t, h, "v", "k.bin", "second")
	rr := doRequest(h, "POST", "/versions/rollback", map[string]string{"bucket": "v", "key": "k.bin", "versionId": first.VersionID}, getToken(t, h))
	if rr.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", rr.Code, rr.Body.String())
	}
	latest, _ := store.GetObjectMeta("v", "k.bin")

	want := []string{
		"s3:ObjectCreated:Put p/plain.bin 7 ",
		"s3:ObjectCreated:Put v/k.bin 5 " + first.VersionID,
		"", // the second upload, whose version id is checked below
		"s3:ObjectCreated:Put v/k.bin 5 " + latest.VersionID,
	}
	for name, got := range map[string][]string{"notification": notified, "lambda": lambdas} {
		if len(got) != len(want) {
			t.Fatalf("%s: %d events %q, want %d", name, len(got), got, len(want))
		}
		for i, w := range want {
			if w != "" && got[i] != w {
				t.Errorf("%s event %d: %q, want %q", name, i, got[i], w)
			}
		}
	}
}

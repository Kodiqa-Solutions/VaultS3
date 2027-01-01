package lambda

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// bodyFunction records the object body of each call it gets.
func bodyFunction(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var bodies []string
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var ev LambdaEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Errorf("bad event: %v", err)
		}
		b, _ := base64.StdEncoding.DecodeString(ev.Object)
		bodies = append(bodies, string(b))
	}))
	t.Cleanup(fn.Close)
	return fn, func() []string { return bodies }
}

// A trigger's max_body_size is set by the bucket owner and was used as is, so
// a trigger with a huge limit made every worker read whole multi-GB objects
// into memory (then base64 and JSON copies of them). The server's own cap now
// bounds it, and larger objects are sent without a body.
func TestTriggerBodyIsCappedByTheServer(t *testing.T) {
	dir := t.TempDir()
	store, err := metadata.NewStore(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fs, _ := storage.NewFileSystem(filepath.Join(dir, "data"))
	store.CreateBucket("own")
	fs.CreateBucketDir("own")
	m := NewTriggerManager(store, fs, config.LambdaConfig{Enabled: true, TimeoutSecs: 5, MaxResponseSize: 1 << 20, MaxBodySize: 16})
	fn, bodies := bodyFunction(t)

	small, big := "0123456789", strings.Repeat("x", 32)
	for key, body := range map[string]string{"small": small, "big": big} {
		if _, _, err := fs.PutObject("own", key, strings.NewReader(body), int64(len(body))); err != nil {
			t.Fatal(err)
		}
	}
	tr := metadata.LambdaTrigger{ID: "t", FunctionURL: fn.URL, IncludeBody: true, MaxBodySize: 1 << 40}
	m.executeTrigger(triggerJob{trigger: tr, bucket: "own", key: "small", size: int64(len(small)), eventType: "s3:ObjectCreated:Put"})
	m.executeTrigger(triggerJob{trigger: tr, bucket: "own", key: "big", size: int64(len(big)), eventType: "s3:ObjectCreated:Put"})
	got := bodies()
	if len(got) != 2 || got[0] != small {
		t.Fatalf("bodies = %q, want the small object's body first", got)
	}
	if got[1] != "" {
		t.Errorf("an object over the server's cap was sent with its %d byte body", len(got[1]))
	}

	if c := (&TriggerManager{}).bodyCap(); c != defaultMaxBodySize {
		t.Errorf("unset cap = %d, want %d", c, defaultMaxBodySize)
	}
}

// In a bucket with versioning the body was read from the plain path, which
// holds the object from before versioning, so the function got old bytes
// under the new version's ETag and version ID.
func TestTriggerBodyIsTheEventsVersion(t *testing.T) {
	m, _, fs := newManager(t)
	fn, bodies := bodyFunction(t)
	if _, _, err := fs.PutObject("own", "k", strings.NewReader("OLD"), 3); err != nil {
		t.Fatal(err)
	}
	const id = "0000000000000001aaaaaaaa"
	if _, _, err := fs.PutObjectVersion("own", "k", id, strings.NewReader("NEW"), 3); err != nil {
		t.Fatal(err)
	}
	tr := metadata.LambdaTrigger{ID: "t", FunctionURL: fn.URL, IncludeBody: true}
	m.executeTrigger(triggerJob{trigger: tr, bucket: "own", key: "k", size: 3, versionID: id, eventType: "s3:ObjectCreated:Put"})
	m.executeTrigger(triggerJob{trigger: tr, bucket: "own", key: "k", size: 3, versionID: "null", eventType: "s3:ObjectCreated:Put"})
	if got := bodies(); len(got) != 2 || got[0] != "NEW" || got[1] != "OLD" {
		t.Errorf("bodies = %q, want the named version, then the null version", got)
	}
}

// An object over the body cap was sent without its body in silence, so a
// function set up with include_body got events without data and nothing said
// why. A warning names the trigger, the object, its size and the cap, once
// per trigger.
func TestTriggerWarnsOnceWhenTheBodyIsDropped(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	dir := t.TempDir()
	store, err := metadata.NewStore(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fs, _ := storage.NewFileSystem(filepath.Join(dir, "data"))
	store.CreateBucket("own")
	fs.CreateBucketDir("own")
	m := NewTriggerManager(store, fs, config.LambdaConfig{Enabled: true, TimeoutSecs: 5, MaxResponseSize: 1 << 20, MaxBodySize: 16})
	fn, _ := bodyFunction(t)
	big := strings.Repeat("x", 32)
	if _, _, err := fs.PutObject("own", "big", strings.NewReader(big), int64(len(big))); err != nil {
		t.Fatal(err)
	}
	tr := metadata.LambdaTrigger{ID: "trig-1", FunctionURL: fn.URL, IncludeBody: true, MaxBodySize: 1 << 40}
	for i := 0; i < 2; i++ {
		m.executeTrigger(triggerJob{trigger: tr, bucket: "own", key: "big", size: int64(len(big)), eventType: "s3:ObjectCreated:Put"})
	}
	out := logs.String()
	if n := strings.Count(out, "level=WARN"); n != 1 {
		t.Fatalf("%d warnings for a dropped body, want 1:\n%s", n, out)
	}
	for _, want := range []string{"trigger_id=trig-1", "bucket=own", "key=big", "size=32", "cap=16"} {
		if !strings.Contains(out, want) {
			t.Errorf("warning lacks %s: %s", want, out)
		}
	}
}

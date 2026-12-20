package replication

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// A delete was sent with a fresh clock, looked older than the object it deleted,
// and the other site often kept it. It is applied now, and an object made after
// the delete is still kept.
func TestReplicatedDeletes(t *testing.T) {
	clock := VectorClock{"remote": 2, "local": 1}
	var d DeleteClocks
	d.Remember(metadata.ObjectMeta{Bucket: "b", Key: "k", VectorClock: clock.Bytes()})
	del := d.Take("b", "k", "remote")
	if clock.Compare(del) != HappenedBefore {
		t.Fatalf("a delete with the clock %v does not follow %v", del, clock)
	}
	if again := d.Take("b", "k", "remote"); clock.Compare(again) == HappenedBefore {
		t.Error("the clock was used twice")
	}
	now := time.Now()
	for name, c := range map[string]struct {
		made, deleted time.Time
		strategy      string
		kept          bool
	}{
		"deleted after it was made":                        {now.Add(-time.Hour), now, "largest-object", false},
		"made again after the delete":                      {now, now.Add(-time.Hour), "last-writer-wins", true},
		"made again after the delete, largest object wins": {now, now.Add(-time.Hour), "largest-object", true},
	} {
		local := newSite(t)
		local.put(t, "b", "k", "data")
		m, err := local.store.GetObjectMeta("b", "k")
		if err != nil {
			t.Fatal(err)
		}
		m.VectorClock, m.LastModified = clock.Bytes(), c.made.Unix()
		if err := local.store.PutObjectMeta(*m); err != nil {
			t.Fatal(err)
		}
		w := NewBiDirectionalWorker(local.store, local.engine, config.ReplicationConfig{SiteID: "local", ConflictStrategy: c.strategy})
		err = w.applyRemoteChange(context.Background(), config.ReplicationPeer{}, ChangeEntry{
			Bucket: "b", Key: "k", EventType: "delete", SiteID: "remote", VectorClock: del, Timestamp: c.deleted.UnixNano(),
		})
		if _, ok := local.read(t, "b", "k"); err != nil || ok != c.kept {
			t.Errorf("%s: kept %v (%v), want %v", name, ok, err, c.kept)
		}
	}
}

// An upload answered here while a change of the same key was on its way was
// replaced by it.
func TestPullKeepsAnUploadMadeDuringTheTransfer(t *testing.T) {
	local := newSite(t)
	local.put(t, "b", "k", "first")
	change := ChangeEntry{Bucket: "b", Key: "k", EventType: "put", SiteID: "remote", VectorClock: VectorClock{"remote": 5}, Seq: 1}
	srv := syncPeerServer(t, []ChangeEntry{change}, nil)
	s := &lateLockStore{StoreAPI: local.store}
	s.then = func() (*metadata.ObjectMeta, error) {
		return &metadata.ObjectMeta{Bucket: "b", Key: "k", ETag: "newer", LastModified: 99}, nil
	}
	w := NewBiDirectionalWorker(s, local.engine, config.ReplicationConfig{SiteID: "local", Peers: []config.ReplicationPeer{{Name: "p", URL: srv.URL}}})
	if err := w.applyRemoteChange(context.Background(), w.peers["p"], change); err == nil {
		t.Error("the change went on over an object it was not decided on")
	}
	if got, _ := local.read(t, "b", "k"); got != "first" {
		t.Errorf("the local object was replaced: %q", got)
	}
}

// A delete made on the other site while its object was still on the way here.
func TestDeleteOfAnObjectStillBeingCopiedIsApplied(t *testing.T) {
	for _, strategy := range []string{"last-writer-wins", "largest-object"} {
		local := newSite(t)
		made := time.Now().Add(-time.Minute)
		put := ChangeEntry{Bucket: "b", Key: "k", EventType: "put", SiteID: "remote", VectorClock: VectorClock{"remote": 2}, Timestamp: made.UnixNano(), Seq: 1}
		del := ChangeEntry{Bucket: "b", Key: "k", EventType: "delete", SiteID: "remote", VectorClock: VectorClock{"remote": 3}, Timestamp: made.Add(20 * time.Second).UnixNano(), Seq: 2}
		srv := syncPeerServer(t, []ChangeEntry{put, del}, nil)
		w := NewBiDirectionalWorker(local.store, local.engine, config.ReplicationConfig{SiteID: "local", ConflictStrategy: strategy, Peers: []config.ReplicationPeer{{Name: "p", URL: srv.URL}}})
		if err := w.applyRemoteChange(context.Background(), w.peers["p"], put); err != nil {
			t.Fatal(err)
		}
		if _, ok := local.read(t, "b", "k"); !ok {
			t.Fatal("setup: the object never arrived")
		}
		if err := w.applyRemoteChange(context.Background(), w.peers["p"], del); err != nil {
			t.Fatal(err)
		}
		if _, ok := local.read(t, "b", "k"); ok {
			t.Errorf("%s: deleted there, kept here", strategy)
		}
	}
}

// After a restart all changes are replayed: the first upload, the delete, and the
// upload made since. The peer sends the object as it is now for either upload.
func TestReplayKeepsAnObjectMadeAgainAfterItsDelete(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	again := now.Add(-time.Minute)
	for _, header := range []bool{true, false} {
		for _, delClock := range []VectorClock{{"remote": 1}, {"remote": 3}} { // from 5.0.18, and now
			local := newSite(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if header {
					w.Header().Set("Last-Modified", again.UTC().Format(http.TimeFormat))
				}
				_, _ = w.Write([]byte("made again"))
			}))
			local.put(t, "b", "k", "made again")
			m, err := local.store.GetObjectMeta("b", "k")
			if err != nil {
				t.Fatal(err)
			}
			m.VectorClock, m.LastModified = VectorClock{"remote": 2}.Bytes(), again.Unix()
			if err := local.store.PutObjectMeta(*m); err != nil {
				t.Fatal(err)
			}
			w := NewBiDirectionalWorker(local.store, local.engine, config.ReplicationConfig{SiteID: "local", ConflictStrategy: "last-writer-wins", Peers: []config.ReplicationPeer{{Name: "p", URL: srv.URL}}})
			for _, c := range []ChangeEntry{
				{EventType: "put", VectorClock: VectorClock{"remote": 2}, Timestamp: now.Add(-time.Hour).UnixNano()},
				{EventType: "delete", VectorClock: delClock, Timestamp: now.Add(-30 * time.Minute).UnixNano()},
			} {
				c.Bucket, c.Key, c.SiteID = "b", "k", "remote"
				if err := w.applyRemoteChange(context.Background(), w.peers["p"], c); err != nil {
					t.Fatal(err)
				}
			}
			if _, ok := local.read(t, "b", "k"); !ok {
				t.Errorf("Last-Modified sent %v, delete clock %v: the replay removed a live object", header, delClock)
			}
			srv.Close()
		}
	}
}

// A key deleted and uploaded again on one site, while the other overwrote the old
// object: the clock of the new upload is fresh, that of the overwrite is not. The
// newer upload stays, or arrives, on both sites. An overwrite that follows the
// object in time as well is applied, and an older one it knew of is not.
func TestUploadAfterADeleteIsNotReplacedByAnOlderOne(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	fresh, carried := VectorClock{"a": 2}, VectorClock{"a": 2, "b": 2}
	for name, c := range map[string]struct {
		local, remote    VectorClock
		localAt, sentAt  time.Duration
		remoteIsTakenNow bool
	}{
		"the site with the new upload": {fresh, carried, -time.Second, -2 * time.Second, false},
		"the site with the overwrite":  {carried, fresh, -2 * time.Second, -time.Second, true},
		"a plain overwrite":            {fresh, carried, -2 * time.Second, -time.Second, true},
		"an old change again":          {carried, fresh, -time.Second, -2 * time.Second, false},
	} {
		local := newSite(t)
		local.put(t, "b", "k", "local")
		m, err := local.store.GetObjectMeta("b", "k")
		if err != nil {
			t.Fatal(err)
		}
		m.VectorClock, m.LastModified = c.local.Bytes(), now.Add(c.localAt).Unix()
		if err := local.store.PutObjectMeta(*m); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("remote")) }))
		w := NewBiDirectionalWorker(local.store, local.engine, config.ReplicationConfig{SiteID: "local", ConflictStrategy: "last-writer-wins", Peers: []config.ReplicationPeer{{Name: "p", URL: srv.URL}}})
		err = w.applyRemoteChange(context.Background(), w.peers["p"], ChangeEntry{
			Bucket: "b", Key: "k", EventType: "put", SiteID: "remote", VectorClock: c.remote, Timestamp: now.Add(c.sentAt).UnixNano(),
		})
		srv.Close()
		if got, _ := local.read(t, "b", "k"); err != nil || (got == "remote") != c.remoteIsTakenNow {
			t.Errorf("%s: %q (%v), want the remote one: %v", name, got, err, c.remoteIsTakenNow)
		}
	}
}

// What the log does not say, or a clock that was set back would get wrong.
func TestChangesOfOneSecondAndOfAClockSetBack(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for name, c := range map[string]struct {
		kind     string
		clock    VectorClock
		at       time.Duration
		peerHas  bool
		peerDown bool
		want     string
		fails    bool
	}{
		"deleted and made again within a second": {"delete", VectorClock{"remote": 3}, 900 * time.Millisecond, true, false, "local", false},
		"made and deleted within a second":       {"delete", VectorClock{"remote": 3}, 900 * time.Millisecond, false, false, "", false},
		"the peer cannot say":                    {"delete", VectorClock{"remote": 3}, 900 * time.Millisecond, false, true, "local", true},
		"an overwrite after a clock set back":    {"put", VectorClock{"remote": 3}, -5 * time.Second, true, false, "remote", false},
	} {
		local := newSite(t)
		local.put(t, "b", "k", "local")
		m, err := local.store.GetObjectMeta("b", "k")
		if err != nil {
			t.Fatal(err)
		}
		// It arrived a minute after it was written there.
		m.VectorClock = VectorClock{"remote": 2}.Bytes()
		m.LastModified, m.OriginArrived, m.OriginTime = now.Unix()+60, now.Unix()+60, now.Unix()
		if err := local.store.PutObjectMeta(*m); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch {
			case c.peerDown:
				w.WriteHeader(http.StatusServiceUnavailable)
			case !c.peerHas:
				w.WriteHeader(http.StatusNotFound)
			default:
				_, _ = w.Write([]byte("remote"))
			}
		}))
		w := NewBiDirectionalWorker(local.store, local.engine, config.ReplicationConfig{SiteID: "local", ConflictStrategy: "last-writer-wins", Peers: []config.ReplicationPeer{{Name: "p", URL: srv.URL}}})
		err = w.applyRemoteChange(context.Background(), w.peers["p"], ChangeEntry{
			Bucket: "b", Key: "k", EventType: c.kind, SiteID: "remote", VectorClock: c.clock, Timestamp: now.Add(c.at).UnixNano(),
		})
		srv.Close()
		if got, _ := local.read(t, "b", "k"); got != c.want || (err != nil) != c.fails {
			t.Errorf("%s: %q (%v), want %q", name, got, err, c.want)
		}
	}
	// A record changed or written anew since has its own time.
	if at := writtenAt(&metadata.ObjectMeta{LastModified: 9, OriginTime: 5, OriginArrived: 8}); at != 9 {
		t.Errorf("the time of an object it no longer is: %d", at)
	}
}

// Only one site ever wrote the object, so nothing is a conflict, whatever the
// strategy. Its clock here is above that of the object made again there.
func TestTheOnlyWriterOfAnObjectIsFollowed(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	for name, c := range map[string]struct {
		kind    string
		clock   uint64
		at      time.Duration
		peerHas bool
		want    string
	}{
		"a smaller overwrite, fresh clock":     {"put", 3, time.Minute, true, "new"},
		"an overwrite in the same second":      {"put", 2, 0, true, "new"},
		"an old change again":                  {"put", 2, -time.Minute, true, "local and larger"},
		"a delete, fresh clock":                {"delete", 1, time.Minute, false, ""},
		"an old delete again":                  {"delete", 5, -time.Minute, true, "local and larger"},
		"a delete with a clock that went back": {"delete", 5, -time.Minute, false, ""},
	} {
		local := newSite(t)
		local.put(t, "b", "k", "local and larger")
		m, err := local.store.GetObjectMeta("b", "k")
		if err != nil {
			t.Fatal(err)
		}
		m.VectorClock, m.LastModified = VectorClock{"remote": 4}.Bytes(), now.Unix()
		if err := local.store.PutObjectMeta(*m); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if !c.peerHas {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte("new"))
		}))
		w := NewBiDirectionalWorker(local.store, local.engine, config.ReplicationConfig{SiteID: "local", ConflictStrategy: "largest-object", Peers: []config.ReplicationPeer{{Name: "p", URL: srv.URL}}})
		err = w.applyRemoteChange(context.Background(), w.peers["p"], ChangeEntry{
			Bucket: "b", Key: "k", EventType: c.kind, SiteID: "remote", VectorClock: VectorClock{"remote": c.clock}, Timestamp: now.Add(c.at).UnixNano(),
		})
		srv.Close()
		if got, _ := local.read(t, "b", "k"); err != nil || got != c.want {
			t.Errorf("%s: %q (%v), want %q", name, got, err, c.want)
		}
	}
}

package tiering

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/durable/crashtest"
)

// A move drops the copy it moved from, so the other one has to be safe first.
// A restore did not sync the name it gave the hot file: a power loss could
// lose both copies of an object stored long ago (issue #66).
func TestTierMovesSurviveAPowerLoss(t *testing.T) {
	disk := crashtest.Watch(t)
	r := newTierRig(t, 30)
	r.putHot(t, "a/b/obj", []byte("only object"), time.Now().Unix())
	if err := r.mgr.migrateToCol("b", "a/b/obj"); err != nil {
		t.Fatal(err)
	}
	coldBase := filepath.Dir(r.cold.ObjectPath("b", "x"))
	if lost := disk.Lost(filepath.Dir(coldBase), r.cold.ObjectPath("b", "a/b/obj")); lost != "" {
		t.Fatalf("moved to cold, but a power loss drops %s", lost)
	}

	// While the restored name cannot be made safe the cold copy stays.
	bad := errors.New("disk error")
	hotDir := filepath.Dir(r.hot.ObjectPath("b", "a/b/obj"))
	disk.Fail = func(dir string) error {
		if dir == hotDir {
			return bad
		}
		return nil
	}
	if err := r.mgr.MigrateToHot("b", "a/b/obj"); !errors.Is(err, bad) {
		t.Fatalf("restore with a failing sync: %v", err)
	}
	if !r.cold.ObjectExists("b", "a/b/obj") {
		t.Fatal("the cold copy was dropped although the hot one is not safe")
	}

	disk.Fail = nil
	if err := r.mgr.MigrateToHot("b", "a/b/obj"); err != nil {
		t.Fatal(err)
	}
	hot := r.hot.ObjectPath("b", "a/b/obj")
	if lost := disk.Lost(filepath.Dir(filepath.Dir(r.hot.ObjectPath("b", "x"))), hot); lost != "" {
		t.Fatalf("restored, but a power loss drops %s", lost)
	}
	if r.cold.ObjectExists("b", "a/b/obj") {
		t.Error("the cold copy was kept after the restore")
	}
}

// The same for a record already marked hot whose data is only in the cold tier
// (5.0.10 left those): the failed restore must be repeatable, or the cold copy
// stays for good and counts twice.
func TestFailedRestoreOfAHotRecordCanBeRepeated(t *testing.T) {
	disk := crashtest.Watch(t)
	r := newTierRig(t, 30)
	r.putHot(t, "a/obj", []byte("data"), time.Now().Unix())
	if err := r.mgr.migrateToCol("b", "a/obj"); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetObjectTier("b", "a/obj", "hot"); err != nil {
		t.Fatal(err)
	}
	bad := errors.New("disk error")
	hotDir := filepath.Dir(r.hot.ObjectPath("b", "a/obj"))
	disk.Fail = func(dir string) error {
		if dir == hotDir {
			return bad
		}
		return nil
	}
	if err := r.mgr.MigrateToHot("b", "a/obj"); !errors.Is(err, bad) {
		t.Fatalf("restore with a failing sync: %v", err)
	}
	disk.Fail = nil
	if err := r.mgr.MigrateToHot("b", "a/obj"); err != nil {
		t.Fatalf("second restore: %v", err)
	}
	if r.cold.ObjectExists("b", "a/obj") || !r.hot.ObjectExists("b", "a/obj") {
		t.Error("the object is not in the hot tier alone")
	}
}

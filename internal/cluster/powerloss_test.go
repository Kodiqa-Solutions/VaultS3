package cluster

import (
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/durable/crashtest"
)

// A shard start that fails on a disk error releases its log, so the next
// attempt works. Left locked, that attempt waited forever with the runtime's
// lock held. Its files then survive a power loss.
func TestShardStartCanBeRepeatedAfterADiskError(t *testing.T) {
	m, err := BuildShardMap(1, 1, ringOf("node-0"), 1)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := NewTransportMux(ln)
	defer func() { _ = mux.Close() }()
	base := t.TempDir()
	rt := NewShardRuntime("node-0", filepath.Join(base, "cluster"), mux,
		&staticAddressProvider{addrs: map[string]string{"node-0": ln.Addr().String()}})

	disk := crashtest.Watch(t)
	dir := filepath.Join(base, "cluster", "shard-0")
	bad := errors.New("disk error")
	for fail := 1; fail <= 2; fail++ { // in the metadata store, then in the start itself
		n := 0
		disk.Fail = func(d string) error {
			if d == dir {
				if n++; n == fail {
					return bad
				}
			}
			return nil
		}
		if _, err := rt.Start(0, m); !errors.Is(err, bad) {
			t.Fatalf("start with failing sync %d: %v", fail, err)
		}
	}
	disk.Fail = nil
	done := make(chan error, 1)
	go func() { _, err := rt.Start(0, m); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the second start waits for the log the first one left locked")
	}
	defer rt.Close()
	for _, f := range []string{"raft-log.db", "meta.db", "snapshots"} {
		if lost := disk.Lost(base, filepath.Join(dir, f)); lost != "" {
			t.Errorf("%s: a power loss drops %s", f, lost)
		}
	}
}

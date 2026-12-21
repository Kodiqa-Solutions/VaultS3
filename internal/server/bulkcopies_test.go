package server

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestBulkCopies(t *testing.T) {
	b := newBulkCopies()
	release := make(chan struct{})
	var started atomic.Int32
	all := make(chan struct{})
	go func() {
		for i := 0; i < 40; i++ {
			b.start(func() { started.Add(1); <-release })
		}
		close(all)
	}()
	time.Sleep(200 * time.Millisecond)
	if n := started.Load(); n != 16 {
		t.Errorf("%d copies at once, want 16", n)
	}
	close(release)
	select {
	case <-all:
	case <-time.After(10 * time.Second):
		t.Fatal("the writer is still waiting")
	}
	if b.skips("n2", nil) {
		t.Error("a node is left out that never failed")
	}
	b.failed("n2", errors.New("no answer"))
	if !b.skips("n2", nil) || b.skips("n3", nil) {
		t.Error("want n2 left out after it failed, and only n2")
	}
	b.until["n2"] = time.Now().Add(-time.Second)
	if b.skips("n2", nil) {
		t.Error("left out for good")
	}

	// A single write waits for nobody.
	var single *bulkCopies
	done := make(chan struct{})
	single.start(func() { close(done) })
	<-done
	single.failed("n2", errors.New("no answer"))
	if single.skips("n2", nil) {
		t.Error("a single write leaves no node out")
	}
}

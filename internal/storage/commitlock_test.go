package storage

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCommitLockIsPerKeyAndLeavesNothingBehind(t *testing.T) {
	unlock := LockCommit("b", "k")
	LockCommit("b", "other")() // another key is free
	got := make(chan struct{})
	go func() { LockCommit("b", "k")(); close(got) }()
	select {
	case <-got:
		t.Fatal("two holders of one key")
	case <-time.After(30 * time.Millisecond):
	}
	unlock()
	unlock() // harmless
	<-got
	commitLocks.mu.Lock()
	defer commitLocks.mu.Unlock()
	if n := len(commitLocks.m); n != 0 {
		t.Errorf("%d locks left in memory", n)
	}
}

// A body still being read by an engine's goroutine must not take the lock once
// the write is over: nobody would give it back.
func TestCommitHoldAfterRelease(t *testing.T) {
	var c CommitHold
	c.Release()
	c.Take("b", "k")
	done := make(chan struct{})
	go func() { LockCommit("b", "k")(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the lock was taken for good")
	}
}

func TestStagedCopyReadsAndSeeks(t *testing.T) {
	s, err := StageCopy(t.TempDir(), strings.NewReader("0123456789"), 10)
	if err != nil {
		t.Fatal(err)
	}
	name := s.f.Name()
	r, err := s.Open()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		off    int64
		whence int
		want   string
	}{{0, io.SeekStart, "0123456789"}, {7, io.SeekStart, "789"}, {2, io.SeekStart, "23456789"}, {-3, io.SeekEnd, "789"}} {
		if _, err := r.Seek(c.off, c.whence); err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(r); err != nil || string(b) != c.want {
			t.Errorf("from %d: %q %v", c.off, b, err)
		}
	}
	if _, err := r.Seek(11, io.SeekStart); err == nil {
		t.Error("sought past the end")
	}
	_ = r.Close()
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Error("the staged file was left behind")
	}
}

// With no room or descriptor for the next volume the full one was closed all the
// same, and every small object was out of reach until a restart.
func TestPackedGoesOnWhenTheNextVolumeCannotBeMade(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPackedEngine(fs, 1024, 1) // every object fills a volume
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	block := p.volPath(p.activeID + 1)
	if err := os.Mkdir(block, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"a", "b", "c"} {
		if k == "c" {
			if err := os.Remove(block); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := p.PutObject("b", k, strings.NewReader(k), 1); err != nil {
			t.Fatalf("put %s: %v", k, err)
		}
	}
	for _, k := range []string{"a", "b", "c"} {
		rc, _, err := p.GetObject("b", k)
		if err != nil {
			t.Fatalf("get %s: %v", k, err)
		}
		if b, _ := io.ReadAll(rc); string(b) != k {
			t.Errorf("%s reads %q", k, b)
		}
		_ = rc.Close()
	}
	if p.activeID == 1 {
		t.Error("the next volume was never started")
	}
}

// Compaction removed a volume while an object in it was on its way into the
// index.
func TestPackedCompactionKeepsObjectsBeingStored(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPackedEngine(fs, 1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	stop := make(chan struct{})
	var bg sync.WaitGroup
	bg.Add(1)
	go func() {
		defer bg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if _, err := p.Compact(0.0001); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Error(err)
					return
				}
			}
		}
	}()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				k := string(rune('a'+w)) + strings.Repeat("x", i%7)
				if _, _, err := p.PutObject("b", k, strings.NewReader(k), int64(len(k))); err != nil {
					t.Error(err)
					return
				}
				rc, _, err := p.GetObject("b", k)
				if err != nil {
					t.Errorf("%s, just stored: %v", k, err)
					return
				}
				_ = rc.Close()
			}
		}()
	}
	wg.Wait()
	close(stop)
	bg.Wait()
}

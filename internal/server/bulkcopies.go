package server

import (
	"log/slog"
	"sync"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/cluster"
)

// bulkCopies limits the copies a writer with no client sends to other nodes, and
// leaves out a node that does not take them: the replica repair brings it up to
// date, and waiting for it with every object would take a migration days. The nil
// value is for single writes: each copy starts at once.
type bulkCopies struct {
	slots chan struct{}

	mu    sync.Mutex
	until map[string]time.Time
}

// bulkPause is how long a node is left out after it failed to take a copy.
const bulkPause = 5 * time.Minute

func newBulkCopies() *bulkCopies {
	return &bulkCopies{slots: make(chan struct{}, 16), until: map[string]time.Time{}}
}

func (b *bulkCopies) skips(node string, nodes *cluster.FailoverProxy) bool {
	if b == nil {
		return false
	}
	if nodes != nil && nodes.IsNodeDown(node) {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return time.Now().Before(b.until[node])
}

func (b *bulkCopies) failed(node string, err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if time.Now().After(b.until[node]) {
		slog.Warn("a node does not take copies, leaving it to the replica repair for now", "node", node, "pause", bulkPause, "error", err)
	}
	b.until[node] = time.Now().Add(bulkPause)
}

func (b *bulkCopies) start(send func()) {
	if b == nil {
		go send()
		return
	}
	b.slots <- struct{}{}
	go func() {
		defer func() { <-b.slots }()
		send()
	}()
}

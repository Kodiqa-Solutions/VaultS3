package server

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
)

// A client that stopped reading its download held the connection, the open file and
// the goroutine for as long as it liked, and every restart for the whole shutdown
// timeout. A fixed limit for the response would cut off large downloads on slow
// links, so the limit here is for progress: each piece sent starts it again.

// sendTimeout is how long a client may take nothing of its answer. Set from
// server.send_timeout_secs, 0 for no limit.
var sendTimeout = config.DefaultSendTimeoutSecs * time.Second

// drainPatience is the same once the server is shutting down: half the time it has
// for that (setSendTimeout).
var drainPatience = 15 * time.Second

const (
	// sendPiece is the most that is written under one deadline. Small, or a slow
	// client could not take a piece in time.
	sendPiece = 64 << 10
	// sendBuffered is what HTTP/2 may still hold when a handler returns.
	sendBuffered = 4 << 10
)

func setSendTimeout(cfg config.ServerConfig) {
	sendTimeout = time.Duration(cfg.EffectiveSendTimeoutSecs()) * time.Second
	if cfg.ShutdownTimeoutSecs > 1 {
		drainPatience = time.Duration(cfg.ShutdownTimeoutSecs) * time.Second / 2
	}
}

// senders are the answers being written on one listener.
type senders struct {
	limit time.Duration

	active   sync.Map // *patientWriter: one lock for all requests cost every one of them
	conns    sync.Map // net.Conn serving a request over HTTP/1.1
	draining atomic.Bool
}

func (s *senders) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pw := &patientWriter{ResponseWriter: w, rc: http.NewResponseController(w), limit: s.limit, h2: r.ProtoMajor >= 2}
		s.active.Store(pw, struct{}{})
		if s.draining.Load() {
			pw.hurry()
		}
		defer func() {
			pw.finish() // still to be hurried while the end of the answer goes out
			s.active.Delete(pw)
		}()
		next.ServeHTTP(pw, r)
	})
}

// drain gives the answers in progress only drainPatience for each piece, also the
// one being written now.
func (s *senders) drain() {
	s.draining.Store(true)
	s.active.Range(func(pw, _ any) bool {
		pw.(*patientWriter).hurry()
		return true
	})
	// And what net/http writes after a handler, the rest of its buffer. A write
	// that makes progress renews it.
	s.conns.Range(func(c, _ any) bool {
		_ = c.(net.Conn).SetWriteDeadline(time.Now().Add(drainPatience))
		return true
	})
}

func draining(limit time.Duration) time.Duration {
	if limit <= 0 {
		return drainPatience
	}
	return min(limit, drainPatience)
}

// idle clears the deadline of a connection between two requests: what the server
// itself writes next (100 Continue, 400) must not meet an old one.
func (s *senders) idle(c net.Conn, state http.ConnState) {
	if t, ok := c.(*tls.Conn); ok && state != http.StateNew && t.ConnectionState().NegotiatedProtocol == "h2" {
		return // its streams have deadlines of their own, and its writes WriteByteTimeout
	}
	switch state {
	case http.StateActive:
		s.conns.Store(c, struct{}{})
	case http.StateIdle:
		s.conns.Delete(c)
		_ = c.SetWriteDeadline(time.Time{})
	case http.StateHijacked, http.StateClosed:
		s.conns.Delete(c)
	}
}

// patientWriter renews the write deadline with every piece of the answer.
type patientWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
	h2 bool
	n  int64

	mu       sync.Mutex
	limit    time.Duration
	setAt    time.Time // when the deadline was last set
	writing  bool
	own      bool // the handler has set a deadline itself
	finished bool
}

func (w *patientWriter) begin() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writing = true
	w.renew()
}

// renew moves the deadline on, unless that was done a moment ago: it costs a timer
// each time, and most answers are written in many small pieces.
func (w *patientWriter) renew() {
	if w.own || w.limit <= 0 {
		return
	}
	now := time.Now()
	if now.Sub(w.setAt) < w.limit/100 {
		return
	}
	w.setAt = now
	_ = w.rc.SetWriteDeadline(now.Add(w.limit))
}

func (w *patientWriter) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writing = false
	// An HTTP/2 stream is reset when its deadline passes, also while nothing is
	// being written: a live stream, or a handler that takes its time.
	if w.h2 && !w.own && w.limit > 0 {
		_ = w.rc.SetWriteDeadline(time.Time{})
		w.setAt = time.Time{}
	}
}

func (w *patientWriter) hurry() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.limit = draining(w.limit)
	w.setAt = time.Time{}
	if w.writing && !w.finished {
		w.renew()
	}
}

// finish covers what the server writes after the handler: the rest of its buffer.
func (w *patientWriter) finish() {
	if w.h2 {
		if w.n > sendBuffered {
			_ = w.FlushError()
		}
	} else {
		w.mu.Lock()
		w.renew()
		w.mu.Unlock()
	}
	w.mu.Lock()
	w.finished = true
	w.mu.Unlock()
}

func (w *patientWriter) Write(p []byte) (n int, err error) {
	for {
		piece := p[n:min(n+sendPiece, len(p))]
		w.begin()
		m, err := w.ResponseWriter.Write(piece)
		w.end()
		n += m
		w.n += int64(m)
		if err != nil || n >= len(p) {
			return n, err
		}
	}
}

// ReadFrom keeps the way on which the system copies a file to the connection itself.
func (w *patientWriter) ReadFrom(r io.Reader) (n int64, err error) {
	rf, ok := w.ResponseWriter.(io.ReaderFrom)
	if !ok {
		return io.Copy(struct{ io.Writer }{w}, r)
	}
	src, left := r, int64(-1)
	outer, limited := r.(*io.LimitedReader)
	if limited {
		src, left = outer.R, outer.N
	}
	for {
		size := int64(sendPiece)
		if limited {
			size = min(size, left)
		}
		if size <= 0 {
			return n, nil
		}
		w.begin()
		m, err := rf.ReadFrom(&io.LimitedReader{R: src, N: size})
		w.end()
		n += m
		w.n += m
		if limited {
			left -= m
			outer.N = left
		}
		if err != nil || m < size {
			return n, err
		}
	}
}

func (w *patientWriter) Flush() { _ = w.FlushError() }

func (w *patientWriter) FlushError() error {
	w.begin()
	defer w.end()
	return w.rc.Flush()
}

// SetWriteDeadline leaves the deadline to a handler that sets one, until it clears it.
func (w *patientWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.own = !t.IsZero()
	return w.rc.SetWriteDeadline(t)
}

func (w *patientWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

package cluster

import (
	"context"
	"io"
	"time"
)

// WithPatience bounds sending body to another node by its progress, not by its size:
// the context ends when the node takes nothing more for patience, or does not answer
// for AnswerPatience once it has everything. Waiting for the source of body does not
// count, which may be a slow client. Call stop when the request is done.
func WithPatience(ctx context.Context, body io.Reader, patience time.Duration) (_ context.Context, _ io.Reader, stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	stalled := time.AfterFunc(patience, cancel)
	return ctx, &patientReader{r: body, stalled: stalled, patience: patience}, func() { stalled.Stop(); cancel() }
}

// AnswerPatience is how long the answer may take once size bytes were sent: with
// erasure coding the node reads and writes the whole file again before it answers.
func AnswerPatience(patience time.Duration, size int64) time.Duration {
	return patience + time.Duration(size/(5<<20))*time.Second
}

type patientReader struct {
	r        io.Reader
	stalled  *time.Timer
	patience time.Duration
	n        int64
}

func (p *patientReader) Read(b []byte) (int, error) {
	p.stalled.Stop()
	n, err := p.r.Read(b)
	p.n += int64(n)
	if err != nil {
		p.stalled.Reset(AnswerPatience(p.patience, p.n))
	} else {
		p.stalled.Reset(p.patience)
	}
	return n, err
}

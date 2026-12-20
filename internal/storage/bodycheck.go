package storage

import (
	"io"
	"time"
)

// BodyCheck reads an object's body and runs a check when its last byte has
// arrived, before the engine puts the object in place. An upload may take long
// enough for the object it replaces to be locked meanwhile.
type BodyCheck struct {
	body  io.Reader
	left  int64 // bytes still expected, negative if unknown
	check func() error
	done  bool
	err   error
}

// NewBodyCheck wraps a body of size bytes (negative if unknown).
func NewBodyCheck(body io.Reader, size int64, check func() error) *BodyCheck {
	return &BodyCheck{body: body, left: size, check: check}
}

func (b *BodyCheck) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	n, err := b.body.Read(p)
	if err != nil && err != io.EOF {
		return n, err
	}
	ended := err == io.EOF
	if b.left >= 0 {
		// An engine told the size may stop reading there and never see the end.
		if b.left -= int64(n); b.left <= 0 {
			b.left, ended = 0, true
		}
	}
	if ended && !b.done {
		b.done = true
		if b.err = b.check(); b.err != nil {
			return 0, b.err // not n: a full read would hide the error
		}
	}
	return n, err
}

// Finish runs the check if reading has not, and returns its error.
func (b *BodyCheck) Finish() error {
	if !b.done {
		b.done = true
		b.err = b.check()
	}
	return b.err
}

// CheckPatience is how long Patiently goes on. A variable for tests.
var CheckPatience = 20 * time.Second

// Patiently returns check repeated while its error only says that it cannot tell
// (unsure): a whole upload should not be thrown away because the cluster had no
// answer for a moment.
func Patiently(check func() error, unsure func(error) bool) func() error {
	return func() error {
		for end := time.Now().Add(CheckPatience); ; time.Sleep(250 * time.Millisecond) {
			err := check()
			if err == nil || !unsure(err) || !time.Now().Before(end) {
				return err
			}
		}
	}
}

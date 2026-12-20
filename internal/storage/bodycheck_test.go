package storage

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// A check that fails when the body has arrived leaves the old object in place,
// and one that passes runs once.
func TestBodyCheckRunsBeforeTheObjectIsReplaced(t *testing.T) {
	bad := errors.New("locked meanwhile")
	for _, size := range []int64{3, -1} {
		fs, err := NewFileSystem(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := fs.PutObject("b", "k", strings.NewReader("old!"), 4); err != nil {
			t.Fatal(err)
		}
		if _, _, err := fs.PutObject("b", "k", NewBodyCheck(strings.NewReader("new"), size, func() error { return bad }), size); !errors.Is(err, bad) {
			t.Errorf("size %d: %v", size, err)
		}
		if n, err := fs.ObjectSize("b", "k"); err != nil || n != 4 {
			t.Errorf("size %d: the object was replaced (%d bytes, %v)", size, n, err)
		}
		runs := 0
		got, err := io.ReadAll(NewBodyCheck(strings.NewReader("new"), size, func() error { runs++; return nil }))
		if err != nil || string(got) != "new" || runs != 1 {
			t.Errorf("size %d: read %q, %v, %d checks", size, got, err, runs)
		}
	}
}

func TestPatientlyWaitsOnlyWhileItCannotTell(t *testing.T) {
	defer func(d time.Duration) { CheckPatience = d }(CheckPatience)
	CheckPatience = 5 * time.Second
	unsure, locked := errors.New("no leader"), errors.New("locked")
	isUnsure := func(err error) bool { return errors.Is(err, unsure) }
	for _, last := range []error{nil, locked} {
		n := 0
		err := Patiently(func() error {
			if n++; n < 3 {
				return unsure
			}
			return last
		}, isUnsure)()
		if !errors.Is(err, last) || n != 3 {
			t.Errorf("got %v after %d tries, want %v after 3", err, n, last)
		}
	}
	CheckPatience = 0
	if err := Patiently(func() error { return unsure }, isUnsure)(); !errors.Is(err, unsure) {
		t.Errorf("patience at an end: %v", err)
	}
}

// The error reaches the writer also for a folder marker, which has no file.
func TestBodyCheckFailsAFolderMarker(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bad := errors.New("locked meanwhile")
	if _, _, err := fs.PutObject("b", "a/", NewBodyCheck(strings.NewReader(""), -1, func() error { return bad }), -1); !errors.Is(err, bad) {
		t.Errorf("marker: %v", err)
	}
}

// An engine that reads exactly the size it was told must see the error on that
// read: it makes no other.
func TestBodyCheckFailsAnExactRead(t *testing.T) {
	bad := errors.New("locked meanwhile")
	b := NewBodyCheck(strings.NewReader("new"), 3, func() error { return bad })
	if _, err := io.ReadFull(b, make([]byte, 3)); !errors.Is(err, bad) {
		t.Fatalf("exact read: %v", err)
	}
}

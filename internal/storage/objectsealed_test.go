package storage

import (
	"bytes"
	"testing"
)

// ObjectSealed answers from the stored blob, and leaves undecided what the
// bytes cannot settle: a headerless blob when a legacy key may have sealed it,
// and an object this engine cannot open.
func TestObjectSealedLeavesUndecidedCasesUnknown(t *testing.T) {
	fs, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.CreateBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	body := []byte("stored as it came")
	if _, _, err := fs.PutObject("b", "plain", bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}

	plain, err := NewPerBucketEngine(fs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sealed, known := plain.ObjectSealed("b", "plain", ""); sealed || !known {
		t.Errorf("headerless blob without a legacy key: sealed=%v known=%v, want plaintext", sealed, known)
	}
	if _, known := plain.ObjectSealed("b", "missing", ""); known {
		t.Error("an object this engine cannot open must be unknown")
	}

	legacy, err := NewPerBucketEngine(fs, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, known := legacy.ObjectSealed("b", "plain", ""); known {
		t.Error("with a legacy key a headerless blob may be legacy ciphertext, so it must be unknown")
	}
}

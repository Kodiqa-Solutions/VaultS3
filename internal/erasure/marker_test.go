package erasure

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

// The folder marker "a/" shares its shard paths with the object "a": writing or
// deleting the marker removed the object's shards.
func TestFolderMarkerLeavesTheObjectOfThatNameAlone(t *testing.T) {
	r := newECRig(t)
	data := bytes.Repeat([]byte("coded"), 2000)
	if _, _, err := r.eng.PutObject("b", "a", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	check := func(after string) {
		t.Helper()
		rc, _, err := r.eng.GetObject("b", "a")
		if err != nil {
			t.Fatalf("after %s: %v", after, err)
		}
		defer func() { _ = rc.Close() }()
		if got, err := io.ReadAll(rc); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("after %s: object changed (%v)", after, err)
		}
	}
	if err := r.eng.DeleteObject("b", "a/"); err != nil {
		t.Fatal(err)
	}
	check("DELETE a/")
	if _, _, err := r.eng.PutObject("b", "a/", strings.NewReader(""), 0); err != nil {
		t.Fatal(err)
	}
	check("PUT a/")
	if rc, size, err := r.eng.GetObject("b", "a/"); err != nil || size != 0 {
		t.Errorf("the marker reads %d bytes (%v)", size, err)
	} else {
		_ = rc.Close()
	}
	if err := r.eng.DeleteObject("b", "a/"); err != nil {
		t.Fatal(err)
	}
	check("DELETE a/ after PUT a/")
}

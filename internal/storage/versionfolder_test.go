package storage

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
)

// Regression (5.0.24 full review): the version folder of "x/null" is the path
// of the null version of "x". A read of that null version opened the folder,
// so the S3 read failed with a 500 instead of falling back to the plain
// object, and checks for a null version file of "x" found one. A delete of it
// failed on the folder. The folder is no version of "x": it reads as missing,
// and deleting the missing version leaves the other key's versions alone.
func TestAVersionFolderOfAnotherKeyIsNoVersion(t *testing.T) {
	f, err := NewFileSystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.CreateBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.PutObjectVersion("b", "x/null", "v1", strings.NewReader("child"), 5); err != nil {
		t.Fatal(err)
	}
	rc, _, err := f.GetObjectVersion("b", "x", "null")
	if err == nil {
		rc.Close()
		t.Fatal("the null version of x reads as the folder of x/null's versions")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the null version of x: %v, want a not-exist error so readers fall back", err)
	}
	if err := f.DeleteObjectVersion("b", "x", "null"); err != nil {
		t.Errorf("deleting the missing null version of x: %v", err)
	}
	rc, _, err = f.GetObjectVersion("b", "x/null", "v1")
	if err != nil {
		t.Fatalf("x/null lost its version: %v", err)
	}
	rc.Close()
}

package storage

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// Objects stored while compression was off are written as they came. A user's
// own gzip or zstd body (a pre-gzipped app.js served with Content-Encoding:
// gzip) began with a compression magic, so once compression was turned on it
// was decoded on read and the client got other bytes than it had stored.
func TestCompressionTurnedOnLaterServesRawCompressedFilesAsStored(t *testing.T) {
	plain := []byte(strings.Repeat("console.log('hi');\n", 50))
	userGzip := gzipped(t, plain)
	userZstd := zstdEncoder.EncodeAll(plain, nil)

	fs, err := NewFileSystem(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	fs.CreateBucketDir("b")
	// Written by the compressor of an older release: the record keeps the
	// plaintext size, so these must still be decoded.
	legacyGzip := gzipped(t, plain)
	legacyZstd := zstdEncoder.EncodeAll(plain, nil)

	records := map[string]int64{}
	put := func(key string, data []byte, recorded int64) {
		if _, _, err := fs.PutObject("b", key, bytes.NewReader(data), int64(len(data))); err != nil {
			t.Fatal(err)
		}
		records[key] = recorded
	}
	put("app.js", userGzip, int64(len(userGzip)))
	put("data.bin", userZstd, int64(len(userZstd)))
	put("old-gzip.txt", legacyGzip, int64(len(plain)))
	put("old-zstd.txt", legacyZstd, int64(len(plain)))
	if _, _, err := fs.PutObjectVersion("b", "ver.js", "v1", bytes.NewReader(userGzip), int64(len(userGzip))); err != nil {
		t.Fatal(err)
	}

	ce := NewCompressedEngine(fs)
	ce.RecordSize = func(bucket, key, versionID string) (int64, bool) {
		if versionID == "v1" && key == "ver.js" {
			return int64(len(userGzip)), true
		}
		if versionID != "" {
			return 0, false
		}
		n, ok := records[key]
		return n, ok
	}
	read := func(rc ReadSeekCloser, size int64, err error) ([]byte, int64) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return got, size
	}
	for key, want := range map[string][]byte{"app.js": userGzip, "data.bin": userZstd, "old-gzip.txt": plain, "old-zstd.txt": plain} {
		got, size := read(ce.GetObject("b", key))
		if !bytes.Equal(got, want) || size != int64(len(want)) {
			t.Errorf("%s: got %d bytes (size %d), want the %d bytes it was stored as", key, len(got), size, len(want))
		}
	}
	got, size := read(ce.GetObjectVersion("b", "ver.js", "v1"))
	if !bytes.Equal(got, userGzip) || size != int64(len(userGzip)) {
		t.Errorf("version: got %d bytes (size %d), want %d", len(got), size, len(userGzip))
	}
	// A Range read seeks within the stored bytes.
	rc, _, err := ce.GetObject("b", "app.js")
	if err != nil {
		t.Fatal(err)
	}
	rc.Seek(2, io.SeekStart)
	tail, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(tail, userGzip[2:]) {
		t.Error("a seek into a raw gzip file does not read the stored bytes")
	}
}

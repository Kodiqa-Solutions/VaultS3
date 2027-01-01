package s3

import (
	"crypto/md5"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ssecHeaders is the SSE-C header triple for a 32 byte key filled with seed.
func mpSSECHeaders(seed byte) []string {
	key := make([]byte, 32)
	for i := range key {
		key[i] = seed + byte(i)
	}
	sum := md5.Sum(key)
	return []string{hdrSSECAlgo, "AES256", hdrSSECKey, base64.StdEncoding.EncodeToString(key),
		hdrSSECKeyMD5, base64.StdEncoding.EncodeToString(sum[:])}
}

func uploadIDOf(t *testing.T, r result) string {
	t.Helper()
	parts := strings.Split(r.body, "<UploadId>")
	if len(parts) < 2 {
		t.Fatalf("no upload id in %s", r.body)
	}
	return strings.Split(parts[1], "</UploadId>")[0]
}

// A multipart upload with a customer key used to ignore the key: the object
// was stored in plaintext and read back without any key. It must be sealed
// with the key like a single PUT is.
func TestMultipartUploadWithSSECIsSealed(t *testing.T) {
	e := newFixEnv(t)
	e.admin(t, http.MethodPut, "/mpc", "").must(t, "bucket")
	hdr := mpSSECHeaders(7)
	other := mpSSECHeaders(99)

	r := e.admin(t, http.MethodPost, "/mpc/k?uploads", "", hdr...)
	expect(t, "create", r, http.StatusOK, "")
	if r.header.Get(hdrSSECKeyMD5) != hdr[5] {
		t.Errorf("create does not echo the key MD5: %q", r.header.Get(hdrSSECKeyMD5))
	}
	id := uploadIDOf(t, r)
	part1 := "TOP-SECRET-PLAINTEXT-MARKER-1"
	part2 := "TOP-SECRET-PLAINTEXT-MARKER-2"

	// A part without the key, or with another key, is refused.
	expect(t, "part without key", e.admin(t, http.MethodPut, "/mpc/k?partNumber=1&uploadId="+id, part1), http.StatusBadRequest, "InvalidRequest")
	expect(t, "part with another key", e.admin(t, http.MethodPut, "/mpc/k?partNumber=1&uploadId="+id, part1, other...), http.StatusBadRequest, "InvalidArgument")

	e.admin(t, http.MethodPut, "/mpc/k?partNumber=1&uploadId="+id, part1, hdr...).must(t, "part 1")
	e.admin(t, http.MethodPut, "/mpc/k?partNumber=2&uploadId="+id, part2, hdr...).must(t, "part 2")
	done := completeXML("1", quotedMD5(part1), "2", quotedMD5(part2))

	// The completion seals the object, so it needs the key too.
	expect(t, "complete without key", e.admin(t, http.MethodPost, "/mpc/k?uploadId="+id, done), http.StatusBadRequest, "InvalidRequest")
	expect(t, "complete", e.admin(t, http.MethodPost, "/mpc/k?uploadId="+id, done, hdr...), http.StatusOK, "")

	raw, err := os.ReadFile(filepath.Join(e.dataDir, "mpc", "k"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "PLAINTEXT-MARKER") {
		t.Errorf("the object is stored in plaintext on disk")
	}
	expect(t, "GET without key", e.admin(t, http.MethodGet, "/mpc/k", ""), http.StatusBadRequest, "InvalidArgument")
	expect(t, "GET with another key", e.admin(t, http.MethodGet, "/mpc/k", "", other...), http.StatusForbidden, "AccessDenied")
	g := e.admin(t, http.MethodGet, "/mpc/k", "", hdr...)
	expect(t, "GET with key", g, http.StatusOK, "")
	if g.body != part1+part2 {
		t.Errorf("GET with key reads %q", g.body)
	}
	// The part boundaries are plaintext offsets, so a part reads back as sent.
	p := e.admin(t, http.MethodGet, "/mpc/k?partNumber=2", "", hdr...)
	expect(t, "GET part 2 with key", p, http.StatusPartialContent, "")
	if p.body != part2 {
		t.Errorf("part 2 reads %q", p.body)
	}
}

// A key on an upload started without one would not be applied, so it is
// refused rather than accepted as if the part were protected.
func TestMultipartPartWithSSECOnPlainUploadIsRefused(t *testing.T) {
	e := newFixEnv(t)
	e.admin(t, http.MethodPut, "/mpp", "").must(t, "bucket")
	id := e.startUpload(t, "mpp", "k")
	expect(t, "part with a key", e.admin(t, http.MethodPut, "/mpp/k?partNumber=1&uploadId="+id, "data", mpSSECHeaders(1)...),
		http.StatusBadRequest, "InvalidRequest")
	// The plain upload still works as it always did.
	e.admin(t, http.MethodPut, "/mpp/k?partNumber=1&uploadId="+id, "data").must(t, "plain part")
	expect(t, "plain complete", e.admin(t, http.MethodPost, "/mpp/k?uploadId="+id, completeXML("1", quotedMD5("data"))), http.StatusOK, "")
	if g := e.admin(t, http.MethodGet, "/mpp/k", ""); g.body != "data" {
		t.Errorf("plain object reads %q", g.body)
	}
}

// SSE-C is not supported on versioned buckets. A single PUT says so; a
// multipart upload says so when it starts, before any part is sent.
func TestMultipartSSECOnVersionedBucketIsRefusedAtCreate(t *testing.T) {
	e := newFixEnv(t)
	e.admin(t, http.MethodPut, "/mpv", "").must(t, "bucket")
	e.admin(t, http.MethodPut, "/mpv?versioning", `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`).must(t, "versioning")
	expect(t, "create with key", e.admin(t, http.MethodPost, "/mpv/k?uploads", "", mpSSECHeaders(3)...), http.StatusNotImplemented, "NotImplemented")
	bad := []string{hdrSSECAlgo, "AES256", hdrSSECKey, "short"}
	expect(t, "create with a bad key", e.admin(t, http.MethodPost, "/mpv/k?uploads", "", bad...), http.StatusBadRequest, "InvalidArgument")
}

// S3 serves part 1 of an object stored in one piece as the whole object, and
// part based downloaders rely on it. It used to answer 400.
func TestGetPartNumberOnSinglePutObject(t *testing.T) {
	e := newFixEnv(t)
	e.admin(t, http.MethodPut, "/pnb", "").must(t, "bucket")
	e.admin(t, http.MethodPut, "/pnb/k", "hello").must(t, "put")
	g := e.admin(t, http.MethodGet, "/pnb/k?partNumber=1", "")
	expect(t, "part 1", g, http.StatusPartialContent, "")
	if g.body != "hello" || g.header.Get("Content-Range") != "bytes 0-4/5" || g.header.Get("X-Amz-Mp-Parts-Count") != "" {
		t.Errorf("part 1 = %q, Content-Range %q, parts count %q", g.body, g.header.Get("Content-Range"), g.header.Get("X-Amz-Mp-Parts-Count"))
	}
	expect(t, "part 2", e.admin(t, http.MethodGet, "/pnb/k?partNumber=2", ""), http.StatusRequestedRangeNotSatisfiable, "InvalidPartNumber")

	e.admin(t, http.MethodPut, "/pnb/empty", "").must(t, "put empty")
	if g := e.admin(t, http.MethodGet, "/pnb/empty?partNumber=1", ""); g.code != http.StatusOK || g.body != "" {
		t.Errorf("part 1 of an empty object: %d %q", g.code, g.body)
	}

	// A multipart object past its last part gets 416 as S3 answers.
	id := e.startUpload(t, "pnb", "mp")
	e.admin(t, http.MethodPut, "/pnb/mp?partNumber=1&uploadId="+id, "one").must(t, "part")
	expect(t, "complete", e.admin(t, http.MethodPost, "/pnb/mp?uploadId="+id, completeXML("1", quotedMD5("one"))), http.StatusOK, "")
	expect(t, "part past the last", e.admin(t, http.MethodGet, "/pnb/mp?partNumber=2", ""), http.StatusRequestedRangeNotSatisfiable, "InvalidPartNumber")
	if g := e.admin(t, http.MethodGet, "/pnb/mp?partNumber=1", ""); g.code != http.StatusPartialContent || g.body != "one" {
		t.Errorf("part 1 of multipart object: %d %q", g.code, g.body)
	}
}

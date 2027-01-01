package api

import (
	"archive/zip"
	"bytes"
	"net/url"
	"strings"
	"testing"
)

// Storage only splits keys on '/', so a key with backslashes or a drive
// letter passed the zip slip check and went into the archive as it was. An
// extractor that treats '\' as a separator on Windows then wrote it outside
// the folder the user extracted into.
func TestZipDownloadEntryNamesAreSafeOnWindows(t *testing.T) {
	h, store := newTestAPI(t)
	tok := getToken(t, h)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	keys := []string{`..\..\Startup\x.bat`, `C:/x.txt`, `a\b`, `a_b`, `plain/file.txt`}
	for _, k := range keys {
		putPlain(t, h, store, "b", k, "data of "+k)
	}
	rr := doRequest(h, "GET", "/buckets/b/download-zip?key="+strings.Join(func() []string {
		var q []string
		for _, k := range keys {
			q = append(q, url.QueryEscape(k))
		}
		return q
	}(), "&key="), nil, tok)
	zr, err := zip.NewReader(bytes.NewReader(rr.Body.Bytes()), int64(rr.Body.Len()))
	if err != nil {
		t.Fatalf("not a zip (%d): %v", rr.Code, err)
	}
	names := map[string]bool{}
	for _, f := range zr.File {
		if strings.Contains(f.Name, `\`) {
			t.Errorf("entry %q holds a backslash", f.Name)
		}
		if len(f.Name) >= 2 && f.Name[1] == ':' {
			t.Errorf("entry %q starts with a drive letter", f.Name)
		}
		if names[f.Name] {
			t.Errorf("entry %q appears twice, one file would overwrite the other", f.Name)
		}
		names[f.Name] = true
	}
	for _, want := range []string{`.._.._Startup_x.bat`, `C_/x.txt`, `a_b`, `plain/file.txt`, zipErrorsName} {
		if !names[want] {
			t.Errorf("entry %q missing, got %v", want, names)
		}
	}
}

// A key that is missing must not take its archive name from a later key that
// exists: `a\b` and `a_b` both map to "a_b", and with `a\b` absent the
// archive must hold `a_b`, and errors.txt must not name `a\b` as the holder.
func TestZipDownloadMissingKeyDoesNotReserveItsName(t *testing.T) {
	h, store := newTestAPI(t)
	tok := getToken(t, h)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	putPlain(t, h, store, "b", "a_b", "real")
	rr := doRequest(h, "GET", "/buckets/b/download-zip?key="+url.QueryEscape(`a\b`)+"&key=a_b", nil, tok)
	zr, err := zip.NewReader(bytes.NewReader(rr.Body.Bytes()), int64(rr.Body.Len()))
	if err != nil {
		t.Fatalf("not a zip (%d): %v", rr.Code, err)
	}
	var got, errorsTxt string
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		buf.ReadFrom(rc)
		rc.Close()
		switch f.Name {
		case "a_b":
			got = buf.String()
		case zipErrorsName:
			errorsTxt = buf.String()
		}
	}
	if got != "real" {
		t.Errorf("entry a_b = %q, want the object a_b; errors.txt: %s", got, errorsTxt)
	}
	if strings.Contains(errorsTxt, "already used") || !strings.Contains(errorsTxt, `a\b: not found`) {
		t.Errorf("errors.txt should list only the missing key a\\b: %q", errorsTxt)
	}
}

package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// signedRelease serves a GitHub release named tag whose assets are a signed
// checksums.txt written for version signed, the way release.yml writes it.
func signedRelease(t *testing.T, tag, signed string) *Updater {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	saved := releaseSigningKey
	t.Cleanup(func() { releaseSigningKey = saved })
	releaseSigningKey = base64.StdEncoding.EncodeToString(pub)

	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	bin := []byte("binary of " + signed)
	_ = tw.WriteHeader(&tar.Header{Name: serverBinaryName(), Size: int64(len(bin)), Mode: 0755})
	_, _ = tw.Write(bin)
	_ = tw.Close()
	_ = gz.Close()
	sum := sha256.Sum256(archive.Bytes())
	v := strings.TrimPrefix(signed, "v")
	checksums := fmt.Sprintf("%s  %s\n%s  vaults3_%s_amd64.deb\n%s  vaults3-%s-1.x86_64.rpm\n%s  vaults3_%s_x86_64.apk\n",
		hex.EncodeToString(sum[:]), assetBaseName(), strings.Repeat("a", 64), v, strings.Repeat("b", 64), v, strings.Repeat("c", 64), v)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(checksums)))

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + defaultRepo + "/releases/latest":
			fmt.Fprintf(w, `{"tag_name":%q,"assets":[{"name":%q,"browser_download_url":%q},{"name":"checksums.txt","browser_download_url":%q},{"name":"checksums.txt.sig","browser_download_url":%q}]}`,
				tag, assetBaseName(), srv.URL+"/a", srv.URL+"/c", srv.URL+"/s")
		case "/a":
			_, _ = w.Write(archive.Bytes())
		case "/c":
			fmt.Fprint(w, checksums)
		case "/s":
			fmt.Fprint(w, sig)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u := New("v5.0.24")
	u.apiBase = srv.URL
	return u
}

func captureInstall(t *testing.T) *[]byte {
	t.Helper()
	var got []byte
	saved := install
	t.Cleanup(func() { install = saved })
	install = func(b []byte) error { got = b; return nil }
	return &got
}

// The signature covers checksums.txt, but the version compared against the
// running one came from the unsigned tag. Anyone able to publish a release
// could attach an older signed release under a higher tag, and every node with
// apply on installed the old binary. The signed file names the version through
// its package names, and that version must be the tag.
func TestAnOldSignedReleaseUnderANewTagIsRefused(t *testing.T) {
	for _, tc := range []struct{ tag, signed string }{
		{"v5.0.99", "5.0.19"}, // downgrade to a release with known advisories
		{"v5.0.99", "4.4.79"}, // crossing back over a major
	} {
		t.Run(tc.tag+" with "+tc.signed, func(t *testing.T) {
			got := captureInstall(t)
			u := signedRelease(t, tc.tag, tc.signed)
			err := u.Apply(context.Background(), false)
			if *got != nil {
				t.Fatalf("installed the binary of %s published under tag %s", tc.signed, tc.tag)
			}
			if err == nil || !strings.Contains(err.Error(), tc.signed) {
				t.Fatalf("err = %v, want a refusal that names the signed version", err)
			}
		})
	}
}

func TestASignedReleaseMatchingItsTagIsInstalled(t *testing.T) {
	got := captureInstall(t)
	u := signedRelease(t, "v5.0.25", "5.0.25")
	if err := u.Apply(context.Background(), false); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if string(*got) != "binary of 5.0.25" {
		t.Fatalf("installed %q", *got)
	}
}

func TestSignedVersion(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"x  vaults3-linux-amd64.tar.gz\nx  vaults3_5.0.24_amd64.deb\nx  vaults3-5.0.24-1.aarch64.rpm\nx  vaults3_5.0.24_x86_64.apk\n", "5.0.24", true},
		{"x  vaults3-linux-amd64.tar.gz\n", "", false},
		{"x  vaults3_5.0.24_amd64.deb\nx  vaults3_5.0.19_arm64.deb\n", "", false},
	} {
		got, err := signedVersion(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("signedVersion(%q) = %q, %v; want %q ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

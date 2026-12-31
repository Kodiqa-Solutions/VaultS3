package s3

import (
	"io"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// A cluster node whose copy of a key is behind (its copy note names another
// object than the record) sends the read to a holder. The check added for
// issue #67 must not take that copy for one replaced during the read and
// answer 503 on every attempt.
func TestAStaleCopyIsStillReadFromAHolder(t *testing.T) {
	for _, tc := range []struct{ name, query string }{{"latest", ""}, {"null version", "?versionId=null"}} {
		t.Run(tc.name, func(t *testing.T) {
			h, store, _, ts := newObjTestServer(t)
			idx, err := metadata.OpenCopyIndex(filepath.Join(t.TempDir(), "copies.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = idx.Close() })
			h.SetCopyIndex(idx)
			called := 0
			h.SetDataHolderFallback(func(w http.ResponseWriter, r *http.Request, b, k string) (bool, bool) {
				called++
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("from the holder"))
				return true, false
			})
			if err := store.CreateBucket("b"); err != nil {
				t.Fatal(err)
			}
			if tc.query != "" {
				if err := store.SetBucketVersioning("b", "Suspended"); err != nil {
					t.Fatal(err)
				}
			}
			mustStatus(t, doSigned(t, http.MethodPut, ts.URL+"/b/doc.bin", []byte("the bytes this node holds")), 200, "put")
			// The record moves on to another object; this node's file and its
			// note stay the old one.
			cur, err := store.GetObjectMeta("b", "doc.bin")
			if err != nil {
				t.Fatal(err)
			}
			cur.ETag = `"0123456789abcdef0123456789abcdef"`
			if err := store.PutObjectMeta(*cur); err != nil {
				t.Fatal(err)
			}
			if cur.VersionID != "" {
				if err := store.PutObjectVersion(*cur); err != nil {
					t.Fatal(err)
				}
			}
			resp := doSigned(t, http.MethodGet, ts.URL+"/b/doc.bin"+tc.query, nil)
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if called == 0 {
				t.Fatalf("not sent to a holder: %d %s", resp.StatusCode, body)
			}
		})
	}
}

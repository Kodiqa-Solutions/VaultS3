package api

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// refusingDeleteStore stands for a cluster whose state machine refuses the
// bucket delete: a write committed through another node after this node
// found the bucket empty.
type refusingDeleteStore struct {
	metadata.StoreAPI
}

func (s refusingDeleteStore) DeleteBucketObjectMeta(bucket string) error {
	return fmt.Errorf("%w: %s", metadata.ErrBucketNotEmpty, bucket)
}

// A dashboard bucket delete the metadata step refuses must keep the bucket's
// policy and this node's folder. The policy used to be removed before that
// step, so the bucket lived on without its Denies.
func TestRefusedDashboardBucketDeleteKeepsPolicyAndFolder(t *testing.T) {
	h, store := newTestAPI(t)
	tok := getToken(t, h)
	if err := store.CreateBucket("b"); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.CreateBucketDir("b"); err != nil {
		t.Fatal(err)
	}
	pol := []byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:DeleteObject","Resource":"arn:aws:s3:::b/*"}]}`)
	if err := store.PutBucketPolicy("b", pol); err != nil {
		t.Fatal(err)
	}
	h.store = refusingDeleteStore{store}
	if rr := doRequest(h, "DELETE", "/buckets/b", nil, tok); rr.Code != http.StatusConflict {
		t.Fatalf("delete refused by the metadata step answered %d: %s", rr.Code, rr.Body.String())
	}
	if got, err := store.GetBucketPolicy("b"); err != nil || len(got) == 0 {
		t.Errorf("a refused delete removed the bucket policy: %q %v", got, err)
	}
	var dataDir string
	if fs, ok := h.engine.(interface{ DataDir() string }); ok {
		dataDir = fs.DataDir()
	}
	if dataDir != "" {
		if _, err := os.Stat(filepath.Join(dataDir, "b")); err != nil {
			t.Errorf("a refused delete removed the bucket folder: %v", err)
		}
	}
}

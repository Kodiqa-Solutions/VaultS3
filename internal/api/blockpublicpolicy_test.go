package api

import (
	"net/http"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
)

// The dashboard's policy editor stored a public policy while the bucket's
// Public Access Block had BlockPublicPolicy on, like S3 PutBucketPolicy did.
// It is refused now; a policy that is not public is still stored.
func TestDashboardPolicyRespectsBlockPublicPolicy(t *testing.T) {
	h, store := newTestAPI(t)
	token := getToken(t, h)
	if err := store.CreateBucket("bpp"); err != nil {
		t.Fatal(err)
	}
	if err := store.PutPublicAccessBlock("bpp", metadata.PublicAccessBlockConfig{BlockPublicPolicy: true}); err != nil {
		t.Fatal(err)
	}
	public := map[string]interface{}{"Statement": []interface{}{map[string]interface{}{
		"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bpp/*"}}}
	if rr := doRequest(h, "PUT", "/buckets/bpp/policy", public, token); rr.Code != http.StatusForbidden {
		t.Fatalf("public policy under BlockPublicPolicy: %d %s, want 403", rr.Code, rr.Body.String())
	}
	if p, err := store.GetBucketPolicy("bpp"); err == nil && len(p) > 0 {
		t.Fatalf("the refused policy was stored: %s", p)
	}
	private := map[string]interface{}{"Statement": []interface{}{map[string]interface{}{
		"Effect": "Allow", "Principal": map[string]interface{}{"AWS": "arn:aws:iam::1:user/alice"}, "Action": "s3:GetObject", "Resource": "arn:aws:s3:::bpp/*"}}}
	if rr := doRequest(h, "PUT", "/buckets/bpp/policy", private, token); rr.Code != http.StatusOK {
		t.Fatalf("a policy that is not public: %d %s", rr.Code, rr.Body.String())
	}
}

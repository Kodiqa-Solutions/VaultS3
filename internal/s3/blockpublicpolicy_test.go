package s3

import (
	"net/http"
	"strings"
	"testing"
)

// PutBucketPolicy stored a public policy while the bucket's Public Access
// Block had BlockPublicPolicy on. AWS answers 403 AccessDenied. Stored, it
// published the bucket the moment the block was turned off, with no second
// request. A policy that is not public is still accepted, and without the
// block a public one is too.
func TestBlockPublicPolicyRefusesAPublicPolicy(t *testing.T) {
	const public = `{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::bpp/*"}]}`
	const private = `{"Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::1:user/alice"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::bpp/*"}]}`
	const block = `<PublicAccessBlockConfiguration><BlockPublicPolicy>true</BlockPublicPolicy></PublicAccessBlockConfiguration>`
	const restrictOnly = `<PublicAccessBlockConfiguration><RestrictPublicBuckets>true</RestrictPublicBuckets></PublicAccessBlockConfiguration>`

	e := newFixEnv(t)
	e.admin(t, http.MethodPut, "/bpp", "").must(t, "bucket")
	e.admin(t, http.MethodPut, "/bpp?publicAccessBlock", block).must(t, "block")

	r := e.admin(t, http.MethodPut, "/bpp?policy", public)
	if r.code != http.StatusForbidden || !strings.Contains(r.body, "AccessDenied") {
		t.Fatalf("public policy under BlockPublicPolicy: %d %s, want 403 AccessDenied", r.code, r.body)
	}
	if got := e.admin(t, http.MethodGet, "/bpp?policy", ""); got.code != http.StatusNotFound {
		t.Fatalf("the refused policy was stored: %d %s", got.code, got.body)
	}
	e.admin(t, http.MethodPut, "/bpp?policy", private).must(t, "a policy that is not public")

	// RestrictPublicBuckets alone does not refuse the write, as on AWS.
	e.admin(t, http.MethodPut, "/bpp?publicAccessBlock", restrictOnly).must(t, "restrict only")
	e.admin(t, http.MethodPut, "/bpp?policy", public).must(t, "public policy without BlockPublicPolicy")
}

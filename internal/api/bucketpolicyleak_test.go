package api

import (
	"encoding/json"
	"testing"
)

// GET /buckets/{b} is gated on s3:ListBucket, and it returned the whole
// bucket policy, which S3 shows only with s3:GetBucketPolicy. A user who may
// only list now gets the page without the policy; one with the grant, and the
// admin, still see it.
func TestBucketDetailShowsThePolicyOnlyWithGetBucketPolicy(t *testing.T) {
	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::b/*","Condition":{"NotIpAddress":{"aws:SourceIp":"10.9.0.0/16"}}}]}`
	for _, c := range []struct {
		name, doc string
		want      bool
	}{
		{"list only", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket"],"Resource":["arn:aws:s3:::b"]}]}`, false},
		{"list and get policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket","s3:GetBucketPolicy"],"Resource":["arn:aws:s3:::b"]}]}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, store := newTestAPI(t)
			tok := consoleSession(t, h, store, c.doc, false)
			if err := store.PutBucketPolicy("b", []byte(policy)); err != nil {
				t.Fatal(err)
			}
			for who, token := range map[string]string{"bob": tok, "admin": getToken(t, h)} {
				rr := doRequest(h, "GET", "/buckets/b", nil, token)
				if rr.Code != 200 {
					t.Fatalf("%s: GET /buckets/b = %d %s", who, rr.Code, rr.Body.String())
				}
				var got map[string]json.RawMessage
				if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				_, has := got["policy"]
				want := c.want || who == "admin"
				if has != want {
					t.Errorf("%s: policy in the reply = %v, want %v", who, has, want)
				}
			}
		})
	}
}

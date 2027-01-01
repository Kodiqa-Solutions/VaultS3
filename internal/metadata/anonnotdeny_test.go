package metadata

import "testing"

// TestAnonymousDenyHonoursNotForms checks that a Deny written with
// NotResource, NotAction or NotPrincipal stops anonymous callers just as it
// stops signed ones. The anonymous evaluation matched Principal, Action and
// Resource only, so every such Deny was skipped and the Allow next to it
// published what the Deny was written to keep private.
func TestAnonymousDenyHonoursNotForms(t *testing.T) {
	s := newPolicyStore(t)
	setPolicy(t, s, `{
	  "Version": "2012-10-17",
	  "Statement": [
	    {"Effect": "Allow", "Principal": "*", "Action": ["s3:Get*", "s3:ListBucket"],
	     "Resource": ["arn:aws:s3:::photos", "arn:aws:s3:::photos/*"]},
	    {"Effect": "Deny", "Principal": "*", "Action": "s3:GetObject",
	     "NotResource": "arn:aws:s3:::photos/public/*"},
	    {"Effect": "Deny", "Principal": "*", "NotAction": ["s3:GetObject", "s3:ListBucket"],
	     "Resource": ["arn:aws:s3:::photos", "arn:aws:s3:::photos/*"]},
	    {"Effect": "Deny", "NotPrincipal": {"AWS": "arn:aws:iam::123456789012:user/alice"},
	     "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::photos"}
	  ]
	}`)

	cases := []struct {
		key, action string
		want        bool
	}{
		{"public/x", "s3:GetObject", true},
		{"secret/x", "s3:GetObject", false},
		{"public/x", "s3:GetObjectTagging", false},
		{"public/x", "s3:GetObjectVersion", false},
	}
	for _, c := range cases {
		if got := s.IsObjectPublicAction("photos", c.key, c.action, nil); got != c.want {
			t.Errorf("IsObjectPublicAction(%s, %s) = %v, want %v", c.key, c.action, got, c.want)
		}
		// The signed path must agree with the anonymous one.
		if denied := s.BucketPolicyDenies("photos", c.key, c.action, "bob", nil); denied == c.want {
			t.Errorf("BucketPolicyDenies(%s, %s) = %v, want %v", c.key, c.action, denied, !c.want)
		}
	}
	if s.IsBucketPublicList("photos", nil) {
		t.Error("listing stays public despite Deny NotPrincipal alice")
	}
	if s.BucketPolicyDenies("photos", "", "s3:ListBucket", "alice", nil) {
		t.Error("alice is excepted by NotPrincipal and must not be denied")
	}
}

// TestAnonymousDenyNamedPrincipalSkipped: a Deny naming a specific
// user in Principal does not apply to anonymous callers.
func TestAnonymousDenyNamedPrincipalSkipped(t *testing.T) {
	s := newPolicyStore(t)
	setPolicy(t, s, `{
	  "Statement": [
	    {"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::photos/*"},
	    {"Effect": "Deny", "Principal": {"AWS": "arn:aws:iam::123456789012:user/bob"},
	     "Action": "s3:GetObject", "Resource": "arn:aws:s3:::photos/*"}
	  ]
	}`)
	if !s.IsObjectPublicRead("photos", "a", nil) {
		t.Error("a Deny naming bob must not block anonymous reads")
	}
}

// TestBucketPolicyActionIgnoresCase: a bucket policy Action is matched
// without regard to case, on both the signed and the anonymous path.
func TestBucketPolicyActionIgnoresCase(t *testing.T) {
	s := newPolicyStore(t)
	setPolicy(t, s, `{
	  "Statement": [
	    {"Effect": "Allow", "Principal": "*", "Action": "s3:getobject*", "Resource": "arn:aws:s3:::photos/*"},
	    {"Effect": "Deny", "Principal": "*", "Action": "S3:GETOBJECTTAGGING", "Resource": "arn:aws:s3:::photos/*"},
	    {"Effect": "Deny", "Principal": "*", "Action": "s3:deleteobject", "Resource": "arn:aws:s3:::photos/*"}
	  ]
	}`)
	if !s.IsObjectPublicRead("photos", "a", nil) {
		t.Error("Allow s3:getobject* must grant s3:GetObject")
	}
	if s.IsObjectPublicAction("photos", "a", "s3:GetObjectTagging", nil) {
		t.Error("Deny S3:GETOBJECTTAGGING must stop s3:GetObjectTagging")
	}
	if !s.BucketPolicyDenies("photos", "a", "s3:DeleteObject", "bob", nil) {
		t.Error("Deny s3:deleteobject must stop a signed s3:DeleteObject")
	}
}

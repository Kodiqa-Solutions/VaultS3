package iam

import "testing"

// TestActionMatchIgnoresCase: AWS action names are case-insensitive, so a
// Deny written as "s3:deleteobject" must stop s3:DeleteObject. Resources
// stay case-sensitive.
func TestActionMatchIgnoresCase(t *testing.T) {
	policies := []Policy{{
		Version: "2012-10-17",
		Statement: []Statement{
			{Effect: "Allow", Action: []string{"S3:*"}, Resource: []string{"arn:aws:s3:::b/*"}},
			{Effect: "Deny", Action: []string{"s3:deleteobject", "s3:DeleteObjectversion"}, Resource: []string{"arn:aws:s3:::b/*"}},
			{Effect: "Deny", NotAction: []string{"s3:get*", "s3:deleteobject", "s3:deleteobjectversion"}, Resource: []string{"arn:aws:s3:::b/ro/*"}},
		},
	}}
	if allowed, deny := EvaluateDetailed(policies, "s3:DeleteObject", "arn:aws:s3:::b/x", nil); allowed || !deny {
		t.Errorf("DeleteObject: allowed=%v explicitDeny=%v, want denied by the lower-case Deny", allowed, deny)
	}
	if allowed, deny := EvaluateDetailed(policies, "s3:DeleteObjectVersion", "arn:aws:s3:::b/x", nil); allowed || !deny {
		t.Errorf("DeleteObjectVersion: allowed=%v explicitDeny=%v", allowed, deny)
	}
	if !Evaluate(policies, "s3:GetObject", "arn:aws:s3:::b/x") {
		t.Error("GetObject must be allowed by S3:*")
	}
	if !Evaluate(policies, "s3:GetObject", "arn:aws:s3:::b/ro/x") {
		t.Error("NotAction s3:get* must exclude GetObject from the Deny")
	}
	if Evaluate(policies, "s3:PutObject", "arn:aws:s3:::b/ro/x") {
		t.Error("PutObject under ro/ must be denied by NotAction")
	}
	if Evaluate(policies, "s3:GetObject", "arn:aws:s3:::B/x") {
		t.Error("resources must stay case-sensitive")
	}
}

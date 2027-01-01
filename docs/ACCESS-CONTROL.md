# Access control

IAM users and policies, CORS, STS, the audit trail, and IP restrictions.

[Documentation index](README.md) · [Back to the project README](../README.md)

---

## IAM (Users, Groups & Policies)

Fine-grained access control with S3-compatible IAM policies. `Action` and `Resource` accept both the bare-string form (`"Action": "s3:GetObject"`) and the array form, as AWS does, so policies copied from AWS documentation work unchanged. Operations on a specific object version are authorized as their own actions, `s3:DeleteObjectVersion` and `s3:GetObjectVersion`, so allowing `s3:DeleteObject` while denying `s3:DeleteObjectVersion` lets people delete recoverably without ever permanently destroying a version. Multi-object deletes are authorized per entry against the same rules, so the batch route is not a way around them:

```python
import requests, json

API = "http://localhost:9000/api/v1"
headers = {"Authorization": "Bearer <jwt-token>", "Content-Type": "application/json"}

# Create an IAM user
requests.post(f"{API}/iam/users", headers=headers, json={"name": "alice"})

# Attach a built-in policy (ReadOnlyAccess, ReadWriteAccess, FullAccess)
requests.post(f"{API}/iam/users/alice/policies", headers=headers,
    json={"policyName": "ReadOnlyAccess"})

# Create an access key for the user. alice has a policy, so with nothing else
# named the key can do exactly what her policies allow.
resp = requests.post(f"{API}/keys", headers=headers, json={"userId": "alice"})
key = resp.json()  # {"accessKey": "...", "secretKey": "...", "access": "user"}

# Create groups and attach policies
requests.post(f"{API}/iam/groups", headers=headers, json={"name": "developers"})
requests.post(f"{API}/iam/groups/developers/policies", headers=headers,
    json={"policyName": "ReadWriteAccess"})

# Add user to group
requests.post(f"{API}/iam/users/alice/groups", headers=headers,
    json={"groupName": "developers"})

# Create custom policies
custom_policy = json.dumps({
    "Version": "2012-10-17",
    "Statement": [{
        "Effect": "Allow",
        "Action": ["s3:GetObject"],
        "Resource": ["arn:aws:s3:::my-bucket/*"]
    }]
})
requests.post(f"{API}/iam/policies", headers=headers,
    json={"name": "MyBucketReadOnly", "document": custom_policy})
```

Policy evaluation follows AWS IAM semantics: default deny, explicit Allow required, explicit Deny always wins. The admin key has full access. Any other key is denied everything until a policy allows it, including a key with no user.

- `arn:aws:s3:::my-bucket/*` is the bucket's **objects**. Bucket-level actions
  (`s3:ListBucket`, `?policy`, `?versioning`, `?lifecycle`, `?quota`, deleting
  the bucket) need the bucket itself, `arn:aws:s3:::my-bucket`. Before 5.0.14
  an object grant covered the bucket too, so `s3:Put*` on `my-bucket/*` could
  change the bucket's policy; a policy that relied on it needs the bucket ARN
  added.
- A **bucket policy's `Deny`** applies to signed requests as well as anonymous
  ones (from 5.0.14), when its `Principal` is `"*"` or names the user
  (`arn:aws:iam::<account>:user/<name>`, or the name), or its `NotPrincipal`
  does not name the user. `NotAction` and `NotResource` work as on AWS. The
  admin key is not affected. Conditions are evaluated as AWS does: a key the
  request does not carry makes `StringEquals`, `StringLike`, `IpAddress`,
  `Bool` and the date operators false, and `StringNotEquals`, `StringNotLike`
  and `NotIpAddress` true; an `...IfExists` operator holds when the key is
  missing, and `Null` tests for it. A `Deny` with an operator VaultS3 does not
  implement (such as `ArnLike` or `NumericLessThan`) is ignored for signed
  requests, with a warning in the log.
- **`aws:SecureTransport`** is true for a request that reached VaultS3 over
  TLS, or that reached a proxy listed in `server.trusted_proxies` over TLS
  (the proxy's `X-Forwarded-Proto: https`). Behind nginx terminating TLS,
  set both, or a "deny without TLS" policy refuses every request. On a
  cluster, a request forwarded to another node keeps the answer for the
  client's connection to the first node.
- **Policy variables** `${aws:username}` and `${aws:userid}` are replaced by
  the caller's user name in `Resource`, `NotResource` and `Condition` values
  (from 5.0.14; before, they were compared as literal text). A statement whose
  variable cannot be resolved grants nothing when it is an `Allow`, and still
  applies when it is a `Deny`.

### What an access key can reach

`POST /api/v1/keys` takes the user and at most one of three choices, and answers
with `access` saying which one applied:

| Request | `access` | The key can reach |
|---|---|---|
| `"buckets": ["photos"]` | `buckets` | Those buckets, on top of the user's own policies |
| `"allBuckets": true` | `all` | Every bucket |
| `"userPoliciesOnly": true` | `user` | Exactly the user's own policies. Refused if the user has none |
| none of them | `user` or `all` | The user's own policies if it has any, every bucket if it has none |

The user is created if it does not exist. Each key keeps its own grant, so issuing
another key for the same user never changes what an earlier one can reach, and a
key's grant is not attached to the user. Deleting a user's last key removes the
user only when the key is what created it. The grant is stored as a policy named
`access-key-<access key>`, removed with the key and refused by policy delete while
the key exists. Deleting a user deletes its keys and any session tokens issued
from it.

The same choices are in `vaults3-cli key create`, as `--bucket`, `--all-buckets` and
`--user-policies`, where one of them is required.

## Anonymous (public) Access

A bucket policy granting an action to `Principal: "*"` lets unauthenticated
callers perform it. The `Resource` is matched as a full object ARN, so a policy
publishes exactly the keys it names and nothing more:

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": "*",
    "Action": "s3:GetObject",
    "Resource": "arn:aws:s3:::my-bucket/public/*"
  }]
}
```

Anonymous `GET my-bucket/public/index.html` succeeds. Anonymous
`GET my-bucket/private/secrets.env` returns 403, because its key is outside the
published prefix.

Rules worth knowing:

- `s3:GetObject` needs an object ARN (`arn:aws:s3:::bucket/*`). A bare
  `arn:aws:s3:::bucket` does not cover the objects in the bucket.
- `s3:ListBucket` is a separate permission on the bucket ARN
  (`arn:aws:s3:::bucket`). Granting object reads never makes the listing public,
  and granting the listing never makes objects readable.
- A statement with no `Resource` grants nothing.
- An explicit `Deny` always wins over an `Allow`.
- `Condition` is evaluated, with the same operators as IAM policies.
  `aws:SourceIp` is the address the connection comes from, never an
  `X-Forwarded-For` header, and `s3:prefix` is set only when the request names a
  prefix. A condition that cannot be decided (a key the request does not carry,
  or an operator VaultS3 does not implement) makes an `Allow` grant nothing and
  a `Deny` still apply. Before 5.0.0 conditions in bucket policies were
  ignored, so a conditional `Allow` granted to everyone.
- **Public Access Block overrides the policy.** With `BlockPublicPolicy` or
  `RestrictPublicBuckets` set, the bucket is never anonymously accessible no
  matter what its policy says.

Static website hosting is separate from all of this: enabling it serves every
object in the bucket to anyone through plain GET and HEAD requests (no query
string), by design, without a public-read policy. Do not enable it on a bucket
holding anything private. Public Access Block (`BlockPublicPolicy` or
`RestrictPublicBuckets`) turns the website off for anonymous visitors, and a
bucket-policy `Deny` for everyone on `s3:GetObject` keeps the objects it names
private (a directory request is judged by its index document). Before 5.0.25
both were ignored and the whole bucket was served. S3 API
calls on a website bucket still need authentication: a listing, `?versionId=`, or
any configuration such as `?policy`. Before 5.0.0 those were answered to anyone
as well.

## CORS per Bucket

Configure Cross-Origin Resource Sharing on a per-bucket basis:

```python
s3.put_bucket_cors(Bucket='my-bucket', CORSConfiguration={
    'CORSRules': [{
        'AllowedOrigins': ['https://example.com'],
        'AllowedMethods': ['GET', 'HEAD', 'PUT', 'POST', 'DELETE'],
        'AllowedHeaders': ['*'],
        'ExposeHeaders': ['ETag', 'x-amz-version-id'],
        'MaxAgeSeconds': 3600,
    }]
})
```

The server responds to `OPTIONS` preflight requests with the configured CORS
headers. A preflight whose origin or method matches no rule is rejected with 403.
Actual responses use the first rule matching both the origin and request method,
and return its `ExposeHeaders` as `Access-Control-Expose-Headers`. Expose `ETag`
when uploading in parts from a browser: JavaScript needs each part's ETag to
complete the multipart upload. `POST` starts and completes the upload; `DELETE`
allows aborting it. CORS does not grant access to a private bucket; requests still
need valid S3 credentials or a presigned URL.

The dashboard's JSON CORS editor and API use `expose_headers` for the same field:

```json
[{"allowed_origins":["https://example.com"],"allowed_methods":["GET","HEAD","PUT","POST","DELETE"],"allowed_headers":["*"],"expose_headers":["ETag","x-amz-version-id"],"max_age_secs":3600}]
```

Existing rules without `ExposeHeaders` / `expose_headers` continue to work and
expose no additional response headers. Bucket responses include `Vary: Origin`,
including requests without an Origin header; preflight responses also vary on
`Access-Control-Request-Method` and `Access-Control-Request-Headers` so shared
caches keep those variants separate.

## STS Temporary Credentials

Issue short-lived access keys for temporary access:

```python
import requests, boto3

API = "http://localhost:9000/api/v1"
headers = {"Authorization": "Bearer <jwt-token>", "Content-Type": "application/json"}

# Create temporary credentials for an IAM user (max 12 hours)
resp = requests.post(f"{API}/sts/session-token", headers=headers,
    json={"durationSecs": 3600, "userId": "alice"})
creds = resp.json()  # {"accessKey", "secretKey", "sessionToken", "expiration"}

# Use temporary credentials with any S3 client
s3 = boto3.client("s3", endpoint_url="http://localhost:9000",
    aws_access_key_id=creds["accessKey"],
    aws_secret_access_key=creds["secretKey"])
```

Temporary keys inherit the IAM user's policies. Expired keys are automatically cleaned up by the lifecycle worker.

## External Authorization Webhook

Delegate the access decision to an HTTP endpoint you run, so entitlements that
live in another system can gate VaultS3 without being copied into IAM policies.
Off by default.

**Auth here means authorization, not authentication.** The hook is asked whether
a caller may perform an action on a resource. It is not asked whether someone may
log in, so a dashboard sign-in never reaches it, and an S3 client has no login
step to intercept in the first place.

```yaml
external_auth:
  enabled: true
  url: "http://authz.internal:8080/authz"
  timeout_ms: 2000
  cache_ttl_secs: 10
  authoritative: false   # deny-only: the webhook can narrow IAM, never widen it
  fail_open: false       # an endpoint that cannot be reached DENIES
  token: ""              # sent as "Authorization: Bearer <token>"
```

`VAULTS3_EXTERNAL_AUTH_URL` sets the URL and switches the feature on.
`VAULTS3_EXTERNAL_AUTH_TOKEN` sets the bearer token, so the shared secret can
come from a Kubernetes Secret rather than a mounted config file.

### Quick start

Requires 4.4.69 or later, and 4.4.71 or later is worth having because the server
explains the admin rule below in its own log rather than leaving you to find it.

1. Set `external_auth.enabled` to `true`.
2. Set `external_auth.url` to your endpoint, for example
   `http://localhost:3000/authorize`.
3. Set `external_auth.token` to a shared secret, for example `demo-key`. Your
   endpoint should reject anything that does not present it.
4. In the dashboard, create an IAM user and an access key **for a non-admin
   user**. This step is the one people miss: the admin identity is never sent to
   the webhook, so testing with the admin credential sends your endpoint nothing
   at all.
5. Point an S3 client at VaultS3 using that access key and secret.
6. Watch your endpoint. The client's opening `ListBucket` is usually the first
   decision to arrive.

VaultS3 POSTs one JSON object per decision:

```json
{
  "accessKey": "63f1432919ecdb3387b8",
  "user": "tester",
  "action": "s3:ListBucket",
  "resource": "arn:aws:s3:::my-bucket",
  "sourceIP": "172.25.144.1"
}
```

and expects `{"allow": true|false, "reason": "..."}` with a `200 OK`.

This walkthrough follows the one [@rscataran](https://github.com/rscataran)
worked out and posted in
[#52](https://github.com/Kodiqa-Solutions/VaultS3/issues/52), which was a better
starting point than the reference material that preceded it here.

### Nothing is reaching my webhook

Two reasons, and between them they explain almost every empty request log.

**You are testing with the admin credential.** The admin identity is never sent
to the webhook, on either the S3 or the dashboard path, so admin requests reach
no endpoint at all. That is deliberate: it is the break-glass route, and an
endpoint that is down or misconfigured must not be able to lock you out of your
own server. Create an IAM user and an access key, and use those. The server says
so once in its log the first time an admin request bypasses the hook, and
`vaults3 diagnose` repeats it.

**A login is not an access decision.** This is an authorization hook, not an
authentication one. Signing into the dashboard mints a session, and an S3 client
has no login step at all, so neither sends anything. The first call that does is
the client's opening `ListBuckets`, and only for a non-admin key.

### The contract

VaultS3 POSTs one JSON object per decision and expects a 200 with `allow`:

```json
{"accessKey": "AKIA...", "user": "bob", "action": "s3:GetObject",
 "resource": "arn:aws:s3:::demo/secret/b.txt", "sourceIP": "10.0.0.4"}
```

```json
{"allow": false, "reason": "secret/ is off limits"}
```

Anything else, a non-200, an unparseable body, a timeout, or a refused
connection, is treated as a failure and resolved by `fail_open`.

### The two modes

**Deny-only (default, `authoritative: false`).** IAM must allow AND the webhook
must allow. The webhook can only narrow access, so an endpoint that is spoofed,
compromised, or simply wrong costs availability rather than every object you
hold. A request IAM already refuses is never sent to the endpoint, so
unauthorized probes do not become traffic on your authorization service.

**Authoritative (`authoritative: true`).** An allow from the webhook grants
access no IAM policy allows, for operators whose entitlements genuinely live
elsewhere. An explicit `Deny` in an IAM policy or bucket policy still refuses, in
both modes, and is never put to the webhook at all.

### What it does not cover

The admin identity is never sent to the webhook, on either the S3 or the
dashboard path. That is deliberate: it is the break-glass route, and a webhook
that is down or misconfigured must not be able to lock you out of your own
server. Scope real users with IAM users and access keys rather than sharing the
admin credential.

The dashboard bucket list is filtered by IAM alone. Asking the webhook once per
bucket would turn one dashboard load into an unbounded fan-out of calls, so a
bucket the webhook would refuse can still appear in the list. Opening it is
still refused.

### Cost

This puts a network hop in front of every authorized request, and the cache is
what keeps it off the hot path. Measured on 8 concurrent readers of a 4 KB
object, driven from a container:

| Configuration | Throughput |
|---|---|
| External auth off | 1913 to 1960 req/s |
| On, `cache_ttl_secs: 10` (default) | 1959 to 1963 req/s |
| On, `cache_ttl_secs: 0` | 217 to 220 req/s |

At the default the feature is free within run-to-run noise. With caching off it
is roughly **9x slower**, because throughput becomes whatever your authorization
endpoint can serve rather than what VaultS3 can. The 220 figure is the limit of
the simple Python endpoint used for the measurement, so a faster endpoint will do
better, but the shape holds: with no cache your storage runs at the speed of your
authorizer. Do not set `0` without meaning it.

The same effect shows on the S3 conformance suite. All 192 tests then gated pass in
every configuration, but with caching off they take 47.7s and make 778 webhook
calls, against 12.6s and 12 calls at the default, and a 12.4s baseline with the
feature off.

`fail_open: false` means the endpoint going down takes storage down with it.
That is the honest cost of external authorization. `fail_open: true` serves the
request instead, which means an outage silently widens access. Every fail-open
allow is logged at WARN, and `vaults3 diagnose` reports the mode.

### A minimal endpoint

```python
import json
from http.server import BaseHTTPRequestHandler, HTTPServer

class H(BaseHTTPRequestHandler):
    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        allow = not (req["action"] == "s3:GetObject" and "/secret/" in req["resource"])
        body = json.dumps({"allow": allow}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

HTTPServer(("0.0.0.0", 8080), H).serve_forever()
```

Unlike notification and lambda endpoints, this URL is not rejected for being a
private address. Those are set by bucket owners over the S3 API, so they are
attacker-controlled. This one is set by you, in your own config, and a private
address is exactly where an authorization service normally lives.

## Audit Trail

Query the persistent audit log of all S3 operations:

```python
# List recent audit entries
requests.get(f"{API}/audit?limit=50", headers=headers)

# Filter by user, time range, or bucket
requests.get(f"{API}/audit?user=alice&limit=10", headers=headers)
requests.get(f"{API}/audit?from=1700000000&to=1700100000", headers=headers)
requests.get(f"{API}/audit?bucket=my-bucket", headers=headers)
```

Each entry records: timestamp, principal, user ID, action, resource, effect (Allow/Deny), source IP, and status code. Old entries are automatically pruned based on `security.audit_retention_days`.

## IP Restrictions

Control access by IP address at global or per-user level:

```yaml
# Global restrictions in config
security:
  ip_allowlist: ["10.0.0.0/8", "192.168.0.0/16"]  # empty = allow all
  ip_blocklist: ["10.0.0.99/32"]  # deny always wins
```

```python
# Per-user IP restrictions via API
requests.put(f"{API}/iam/users/alice/ip-restrictions", headers=headers,
    json={"allowedCidrs": ["10.0.0.0/8", "::1/128"]})

# Clear restrictions (allow from anywhere)
requests.put(f"{API}/iam/users/alice/ip-restrictions", headers=headers,
    json={"allowedCidrs": []})
```

Evaluation order: global blocklist (deny wins) → global allowlist → per-user allowlist. Admin keys are exempt from the allowlists, but the global blocklist applies to them, on the S3 API and in the dashboard (its login and OIDC endpoints included). Supports both IPv4 and IPv6 CIDR notation.


## Presigned Upload Restrictions

An uploader using a presigned URL may only send `x-amz-*` headers (metadata,
ACL, checksums) that were included when the URL was signed; any other is
refused with `AccessDenied`, as on AWS. `X-Amz-Content-Sha256`, `X-Amz-Cf-Id`
and `X-Amz-User-Agent` are allowed unsigned.

Generate presigned PUT URLs with server-enforced restrictions:

```python
import requests

API = "http://localhost:9000/api/v1"
headers = {"Authorization": "Bearer <jwt-token>", "Content-Type": "application/json"}

# Generate restricted presigned PUT URL
resp = requests.post(f"{API}/presign", headers=headers, json={
    "bucket": "uploads",
    "key": "images/photo.jpg",
    "method": "PUT",
    "expires": 3600,
    "maxSize": 10485760,               # 10MB max
    "allowTypes": "image/jpeg,image/png",  # only images
    "requirePrefix": "images/"         # must upload to images/
})
url = resp.json()["url"]

# Upload within restrictions — succeeds
requests.put(url, data=image_data, headers={"Content-Type": "image/jpeg"})

# Upload too large / wrong type / wrong prefix — 403 Forbidden
```

Restriction parameters (`X-Vault-MaxSize`, `X-Vault-AllowTypes`, `X-Vault-RequirePrefix`) are embedded in the signed URL and validated server-side.

# Data management

Versioning, object lock, lifecycle, compression, packing, tiering, backup, and snapshots.

[Documentation index](README.md) · [Back to the project README](../README.md)

---

## Object Versioning

Enable versioning on a bucket to keep multiple versions of objects:

```python
import boto3

s3 = boto3.client('s3', endpoint_url='http://localhost:9000',
    aws_access_key_id='vaults3-admin',
    aws_secret_access_key='vaults3-secret-change-me')

# Enable versioning
s3.put_bucket_versioning(Bucket='my-bucket',
    VersioningConfiguration={'Status': 'Enabled'})

# Upload creates a new version each time
s3.put_object(Bucket='my-bucket', Key='file.txt', Body=b'v1')
s3.put_object(Bucket='my-bucket', Key='file.txt', Body=b'v2')

# Get specific version
s3.get_object(Bucket='my-bucket', Key='file.txt', VersionId='...')

# Delete creates a delete marker (versions preserved)
s3.delete_object(Bucket='my-bucket', Key='file.txt')

# Permanently delete a specific version
s3.delete_object(Bucket='my-bucket', Key='file.txt', VersionId='...')
```

## Object Locking (WORM)

Protect objects from deletion with legal holds or retention policies:

```python
# Legal hold — prevents deletion regardless
s3.put_object_legal_hold(Bucket='my-bucket', Key='file.txt', VersionId='...',
    LegalHold={'Status': 'ON'})

# Retention — prevents deletion until date
s3.put_object_retention(Bucket='my-bucket', Key='file.txt', VersionId='...',
    Retention={'Mode': 'COMPLIANCE', 'RetainUntilDate': '2030-01-01T00:00:00Z'})
```


## Bucket Default Retention

Set default object retention on a versioned bucket, all new objects automatically inherit the retention policy:

```python
from botocore.auth import SigV4Auth
from botocore.credentials import Credentials
from botocore.awsrequest import AWSRequest
import requests

# Set default retention (requires versioning enabled)
url = "http://localhost:9000/my-bucket?object-lock"
body = b"""<?xml version="1.0" encoding="UTF-8"?>
<ObjectLockConfiguration>
  <Rule>
    <DefaultRetention>
      <Mode>GOVERNANCE</Mode>
      <Days>30</Days>
    </DefaultRetention>
  </Rule>
</ObjectLockConfiguration>"""

creds = Credentials("vaults3-admin", "vaults3-secret-change-me")
req = AWSRequest(method="PUT", url=url, data=body, headers={"Content-Type": "application/xml"})
SigV4Auth(creds, "s3", "us-east-1").add_auth(req)
requests.put(url, headers=dict(req.headers), data=body)

# All new objects now get 30-day GOVERNANCE retention automatically
s3.put_object(Bucket='my-bucket', Key='file.txt', Body=b'protected')
# file.txt cannot be deleted for 30 days
```

Modes: `GOVERNANCE` (admin can bypass with special header) or `COMPLIANCE` (nobody can shorten/remove until expiry). Requires versioning to be enabled on the bucket.


## Lifecycle Rules

Auto-delete objects after a specified number of days:

```python
s3.put_bucket_lifecycle_configuration(Bucket='my-bucket',
    LifecycleConfiguration={
        'Rules': [{
            'ID': 'expire-logs',
            'Expiration': {'Days': 30},
            'Filter': {'Prefix': 'logs/'},
            'Status': 'Enabled',
        }]
    })
```

Abort incomplete multipart uploads (from killed or failed clients) after a number of days, reclaiming the uploaded parts. A rule may specify only this action, with no object expiration:

```python
s3.put_bucket_lifecycle_configuration(Bucket='my-bucket',
    LifecycleConfiguration={
        'Rules': [{
            'ID': 'abort-stale-uploads',
            'AbortIncompleteMultipartUpload': {'DaysAfterInitiation': 7},
            'Filter': {'Prefix': ''},
            'Status': 'Enabled',
        }]
    })
```

The background worker scans periodically (configurable interval, default 1 hour) and deletes expired objects and aborts stale multipart uploads (removing both their metadata and their part files on disk). Locked objects (legal hold or retention) are skipped.

What a rule can say is limited, and anything beyond it is refused with `501 NotImplemented` and not stored:

- One rule per bucket, filtered by prefix (`Filter>Prefix`, or the older rule-level `Prefix`).
- Tag filters, `And` filters, object size filters, several rules, `NoncurrentVersionExpiration`, transitions, expiration by `Date` and `ExpiredObjectDeleteMarker` are not supported.

Before 5.0.0 those were accepted and silently dropped, so such a rule was stored as one that expires every object in the bucket. See `docs/UPGRADING.md` for how to check a bucket.

## Compression

Enable zstd compression to reduce storage usage:

```yaml
compression:
  enabled: true
```

All objects are transparently compressed (zstd) on write and decompressed on read. Objects written by older gzip builds are still read correctly.

**Compression works with encryption at rest.** Compression runs on the plaintext, before encryption, so the two compose: a 216 KB highly repetitive payload with both enabled is stored in 123 bytes. This was not always true. Encryption used to wrap compression, so the compressor was handed ciphertext, which does not compress, and the same payload occupied 216,056 bytes, exactly 1.00x, while still costing the CPU to attempt it. Objects written under that layering are still read correctly and need no rewrite, but they keep the size they were stored at, so the saving on an existing deployment appears as data is rewritten rather than at upgrade time.

Both directions stream, so a large object costs a compression window rather than a copy of itself: peak memory scales with concurrency, not with concurrency multiplied by object size. Objects are written in the zstd seekable format: independent frames of 1 MiB plaintext followed by a seek table, so a Range or part read decompresses just the frame that holds the offset instead of the whole object, and an upload that does not declare its length streams like any other because the size is recorded in the table rather than a frame header. Single-frame zstd and gzip objects written by earlier builds still read, and a Range read on them positions the decoder by discarding up to the offset rather than holding the decompressed object in memory.

## Small-file packing (experimental)

For workloads with huge numbers of tiny objects, packing stores small objects as
independent zstd frames inside large append-only **volume** files (with byte-offset
locations in BoltDB) instead of one file per object, avoiding per-file overhead.
Objects larger than `max_object_size` are stored as individual files as usual.

```yaml
packing:
  enabled: true
  max_object_size: 1048576       # objects this size (bytes) or smaller are packed
  volume_max_size: 1073741824    # roll to a new volume past this size
  compact_interval_hours: 24     # background dead-space reclamation; 0 = disabled
  compact_min_dead_ratio: 0.5    # compact a volume once half of it is dead space
```

Deleted/overwritten objects leave dead space in volumes. It is reclaimed by
background compaction (or on demand via `POST /api/v1/compact`). Packing is
**experimental** and does not yet compose with encryption or erasure coding (it is
skipped, with a warning, if either is enabled).


## Data Tiering

Automatically migrate infrequently accessed objects to a cold storage directory:

```yaml
tiering:
  enabled: true
  cold_data_dir: "./cold_data"
  migrate_after_days: 30
  scan_interval_secs: 3600
```

The scan moves an object that has not been read or written for
`migrate_after_days` to `cold_data_dir`, as the file it is on disk, so an
encrypted or compressed object stays encrypted or compressed there. It is still
read from there: GET, Range and HEAD work as before, a PUT writes the new data
to the hot directory and drops the cold copy, and a delete removes it from both.
Bucket sizes and quotas count both directories. RestoreObject, or the `hot`
direction below, moves an object back.

- `cold_data_dir` must be writable by the server's user (uid 1000 in the Docker
  image). A volume mounted there owned by root makes every move fail with
  `permission denied`.
- `cold_data_dir` must be outside `data_dir` (and not contain it). The server
  refuses to start otherwise: files under the data directory without metadata
  are what the reclaim scan deletes.
- Only the current object of an unversioned key moves. Versioned objects stay
  in the hot directory.
- Moves are off on a cluster and with erasure coding or small-file packing,
  where an object is not one file at its path: the scan does not run and the
  `cold` direction answers 409. Restores still work.
- Before 5.0.12 nothing read the cold directory, so 5.0.11 stopped moving
  objects there. Objects an earlier version moved there are read again after
  the upgrade.

```bash
# Check tiering status (hot/cold counts and sizes)
curl http://localhost:9000/api/v1/tiering/status -H "Authorization: Bearer <token>"

# Move an object back from the cold tier
curl -X POST http://localhost:9000/api/v1/tiering/migrate \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"bucket":"my-bucket","key":"archive/old-file.zip","direction":"hot"}'

# or, with any S3 client
aws s3api restore-object --bucket my-bucket --key archive/old-file.zip --restore-request Days=1
```

## Backup Scheduler

Schedule automatic backups to local directories:

```yaml
backup:
  enabled: true
  targets:
    - name: "local-backup"
      type: "local"
      path: "/backups/vaults3"
  schedule_cron: "0 2 * * *"   # daily at 2am
  retention_days: 30
  incremental: false            # true for incremental backups
```

Monitor and trigger backups via API:

```bash
# Check backup status
curl http://localhost:9000/api/v1/backups/status -H "Authorization: Bearer <token>"

# List backup history
curl http://localhost:9000/api/v1/backups -H "Authorization: Bearer <token>"

# Trigger immediate backup
curl -X POST http://localhost:9000/api/v1/backups/trigger -H "Authorization: Bearer <token>"
```

Incremental backups copy objects modified since the last successful backup, and objects whose copy in the target is missing or differs in size or date. Full backups copy the complete object store.

In the target every object is a file at `<bucket>/<key>`. When a file and a folder would need the same name (the objects `a` and `a/b`), the object is stored as `a.vaults3-object`: remove that ending when you restore it.

## Git-like Versioning

Compare, tag, and rollback object versions:

```bash
# Diff two versions (text files show line-by-line diff, binary shows metadata only)
curl "http://localhost:9000/api/v1/versions/diff?bucket=my-bucket&key=file.txt&v1=VERSION_A&v2=VERSION_B" \
  -H "Authorization: Bearer <token>"

# Tag a version with a label
curl -X POST http://localhost:9000/api/v1/versions/tags \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"bucket":"my-bucket","key":"file.txt","versionId":"VERSION_ID","tag":"v1.0"}'

# List tags for an object
curl "http://localhost:9000/api/v1/versions/tags?bucket=my-bucket&key=file.txt" \
  -H "Authorization: Bearer <token>"

# Delete a tag
curl -X DELETE "http://localhost:9000/api/v1/versions/tags?bucket=my-bucket&key=file.txt&tag=v1.0" \
  -H "Authorization: Bearer <token>"

# Rollback to a specific version (copies old version content as latest)
curl -X POST http://localhost:9000/api/v1/versions/rollback \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -d '{"bucket":"my-bucket","key":"file.txt","versionId":"VERSION_ID"}'
```

Text diffs use LCS (Longest Common Subsequence) to produce unified diffs with add/remove/equal lines. Binary files show only size and metadata differences.

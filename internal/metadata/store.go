package metadata

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/durable"
	"github.com/Kodiqa-Solutions/VaultS3/internal/iam"
	bolt "go.etcd.io/bbolt"
)

var (
	bucketsBucket           = []byte("buckets")
	keysBucket              = []byte("access_keys")
	objectsBucket           = []byte("objects")
	multipartBucket         = []byte("multipart_uploads")
	partsBucket             = []byte("multipart_parts")
	policiesBucket          = []byte("bucket_policies")
	objectVersionsBucket    = []byte("object_versions")
	lifecycleBucket         = []byte("lifecycle_rules")
	websitesBucket          = []byte("website_configs")
	iamUsersBucket          = []byte("iam_users")
	iamGroupsBucket         = []byte("iam_groups")
	iamPoliciesBucket       = []byte("iam_policies")
	corsBucket              = []byte("cors_configs")
	auditBucket             = []byte("audit_trail")
	notificationBucket      = []byte("notification_configs")
	replicationQueueBucket  = []byte("replication_queue")
	replicationStatusBucket = []byte("replication_status")
	backupHistoryBucket     = []byte("backup_history")
	versionTagsBucket       = []byte("version_tags")
	lambdaTriggersBucket    = []byte("lambda_triggers")
	encryptionConfigBucket  = []byte("encryption_configs")
	publicAccessBlockBucket = []byte("public_access_blocks")
	loggingConfigBucket     = []byte("logging_configs")
	changeLogBucket         = []byte("change_log")
	replicationConfigBucket = []byte("replication_configs")
	serverSettingsBucket    = []byte("server_settings")
	bucketStatsBucket       = []byte("bucket_stats")
	bucketStoredBucket      = []byte("bucket_stored")
)

type Store struct {
	db *bolt.DB
}

type LifecycleRule struct {
	ID                              string            `json:"id,omitempty"`
	ExpirationDays                  int               `json:"expiration_days"`
	Prefix                          string            `json:"prefix,omitempty"`
	Status                          string            `json:"status"` // "Enabled" or "Disabled"
	TagFilter                       map[string]string `json:"tag_filter,omitempty"`
	NoncurrentVersionExpirationDays int               `json:"noncurrent_version_expiration_days,omitempty"`
	MaxNoncurrentVersions           int               `json:"max_noncurrent_versions,omitempty"`
	AbortIncompleteMultipartDays    int               `json:"abort_incomplete_multipart_days,omitempty"`
	ExpiredObjectDeleteMarker       bool              `json:"expired_object_delete_marker,omitempty"`
	ObjectSizeGreaterThan           int64             `json:"object_size_greater_than,omitempty"`
	ObjectSizeLessThan              int64             `json:"object_size_less_than,omitempty"`
}

type LifecycleConfig struct {
	Rules []LifecycleRule `json:"rules"`
}

type WebsiteConfig struct {
	IndexDocument string `json:"index_document"`
	ErrorDocument string `json:"error_document,omitempty"`
}

type BucketInfo struct {
	Name                 string            `json:"name"`
	CreatedAt            time.Time         `json:"created_at"`
	MaxSizeBytes         int64             `json:"max_size_bytes,omitempty"`         // 0 = unlimited
	MaxObjects           int64             `json:"max_objects,omitempty"`            // 0 = unlimited
	Versioning           string            `json:"versioning,omitempty"`             // "Enabled", "Suspended", or ""
	DefaultRetentionMode string            `json:"default_retention_mode,omitempty"` // "GOVERNANCE" or "COMPLIANCE"
	DefaultRetentionDays int               `json:"default_retention_days,omitempty"`
	ObjectLockEnabled    bool              `json:"object_lock_enabled,omitempty"` // set at creation; requires versioning
	Tags                 map[string]string `json:"tags,omitempty"`
	// FIFOQuota is no longer read (5.0.11). Nothing ever set it, and the
	// eviction it enabled deleted the bucket's oldest objects on the strength
	// of an upload's declared size, before its body arrived. Kept so stored
	// records still decode.
	FIFOQuota bool `json:"fifo_quota,omitempty"`
	// Durability overrides (issue #39). Both are pointers so that "not set" is
	// distinct from "set to off": an unset bucket follows the server defaults, and
	// only an explicit choice overrides them.
	//
	// ErasureEnabled controls whether new objects are erasure coded, and
	// ReplicaCount how many cluster nodes hold a copy. Together they decide what a
	// bucket costs on disk, which lets scratch data be stored once while data that
	// matters keeps its parity and replicas.
	ErasureEnabled *bool `json:"erasure_enabled,omitempty"`
	ReplicaCount   *int  `json:"replica_count,omitempty"`
}

// Durability describes how a bucket's data is protected, after the bucket's own
// overrides are applied to the server defaults.
type Durability struct {
	ErasureEnabled bool `json:"erasureEnabled"`
	ReplicaCount   int  `json:"replicaCount"`
	// Explicit reports whether the bucket overrides the server default, so the API
	// and dashboard can show "inherited" instead of implying a per-bucket choice.
	ErasureExplicit bool `json:"erasureExplicit"`
	ReplicaExplicit bool `json:"replicaExplicit"`
}

type AccessKey struct {
	AccessKey    string    `json:"access_key"`
	SecretKey    string    `json:"secret_key"`
	CreatedAt    time.Time `json:"created_at"`
	UserID       string    `json:"user_id,omitempty"`
	ExpiresAt    int64     `json:"expires_at,omitempty"`     // unix timestamp, 0=never
	SessionToken string    `json:"session_token,omitempty"`  // STS session identifier
	SourceUserID string    `json:"source_user_id,omitempty"` // user who created this STS key
	Description  string    `json:"description,omitempty"`
	Status       string    `json:"status,omitempty"` // "Active" or "Inactive", default Active
	// PolicyName is the policy this key was issued with. It belongs to the key,
	// not to its user, so two keys for one user can reach different buckets.
	PolicyName string `json:"policy_name,omitempty"`
}

type IAMUser struct {
	Name         string    `json:"name"`
	CreatedAt    time.Time `json:"created_at"`
	PolicyARNs   []string  `json:"policy_arns,omitempty"`
	Groups       []string  `json:"groups,omitempty"`
	AllowedCIDRs []string  `json:"allowed_cidrs,omitempty"`
	// KeyManaged marks a user that exists only because an access key was issued
	// for it, so it is removed with its last key. A user created on purpose is
	// never removed that way.
	KeyManaged bool `json:"key_managed,omitempty"`
}

type IAMGroup struct {
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"created_at"`
	PolicyARNs []string  `json:"policy_arns,omitempty"`
}

type IAMPolicy struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	Document  string    `json:"document"` // raw JSON policy document
}

type CORSRule struct {
	AllowedOrigins []string `json:"allowed_origins"`
	AllowedMethods []string `json:"allowed_methods"`
	AllowedHeaders []string `json:"allowed_headers,omitempty"`
	ExposeHeaders  []string `json:"expose_headers,omitempty"`
	MaxAgeSecs     int      `json:"max_age_secs,omitempty"`
}

type CORSConfig struct {
	Rules []CORSRule `json:"rules"`
}

type LambdaTriggerFilter struct {
	Prefix string `json:"prefix,omitempty"`
	Suffix string `json:"suffix,omitempty"`
}

type LambdaTrigger struct {
	ID                string              `json:"id"`
	FunctionURL       string              `json:"function_url"`
	Events            []string            `json:"events"`
	Filters           LambdaTriggerFilter `json:"filters,omitempty"`
	OutputBucket      string              `json:"output_bucket,omitempty"`
	OutputKeyTemplate string              `json:"output_key_template,omitempty"`
	IncludeBody       bool                `json:"include_body"`
	MaxBodySize       int64               `json:"max_body_size,omitempty"`
}

type BucketLambdaConfig struct {
	Triggers []LambdaTrigger `json:"triggers"`
}

type BucketEncryptionConfig struct {
	SSEAlgorithm string `json:"sse_algorithm"` // "AES256" or "aws:kms"
	KMSKeyID     string `json:"kms_key_id,omitempty"`
	// Per-bucket envelope encryption (see docs/design/per-bucket-encryption.md).
	// KeyVersion is the current data-key version (0 = no per-bucket key); WrappedDEKs
	// maps each version to its KEK-wrapped data key. Only wrapped keys are stored.
	KeyVersion  int            `json:"key_version,omitempty"`
	WrappedDEKs map[int][]byte `json:"wrapped_deks,omitempty"`
	// Shredded records that the bucket's keys were destroyed (crypto-shred).
	// Objects written before it are unreadable for good, and the bucket's
	// default encryption is off until it is enabled again.
	Shredded bool `json:"shredded,omitempty"`
}

type PublicAccessBlockConfig struct {
	BlockPublicAcls       bool `json:"block_public_acls"`
	IgnorePublicAcls      bool `json:"ignore_public_acls"`
	BlockPublicPolicy     bool `json:"block_public_policy"`
	RestrictPublicBuckets bool `json:"restrict_public_buckets"`
}

type BucketLoggingConfig struct {
	TargetBucket string `json:"target_bucket"`
	TargetPrefix string `json:"target_prefix,omitempty"`
}

type NotificationFilterRule struct {
	Name  string `json:"name"` // "prefix" or "suffix"
	Value string `json:"value"`
}

type NotificationEndpointConfig struct {
	ID       string                   `json:"id"`
	Events   []string                 `json:"events"`
	Filters  []NotificationFilterRule `json:"filters,omitempty"`
	Endpoint string                   `json:"endpoint"`
}

type BucketNotificationConfig struct {
	Webhooks []NotificationEndpointConfig `json:"webhooks"`
}

type AuditEntry struct {
	Time       int64  `json:"time"`      // unix nanos
	Principal  string `json:"principal"` // access key
	UserID     string `json:"user_id"`
	Action     string `json:"action"`   // s3:GetObject, etc.
	Resource   string `json:"resource"` // arn:aws:s3:::bucket/key
	Effect     string `json:"effect"`   // Allow, Deny
	SourceIP   string `json:"source_ip"`
	StatusCode int    `json:"status_code"`
}

type ReplicationEvent struct {
	ID          uint64 `json:"id"`
	Type        string `json:"type"` // "put" or "delete"
	Bucket      string `json:"bucket"`
	Key         string `json:"key"`
	VersionID   string `json:"version_id,omitempty"`
	ETag        string `json:"etag,omitempty"`
	Peer        string `json:"peer"`
	Size        int64  `json:"size"`
	RetryCount  int    `json:"retry_count"`
	NextRetryAt int64  `json:"next_retry_at"` // unix timestamp
	CreatedAt   int64  `json:"created_at"`    // unix timestamp
}

type ReplicationStatus struct {
	Peer         string `json:"peer"`
	QueueDepth   int    `json:"queue_depth"`
	LastSyncTime int64  `json:"last_sync_time"`
	LastError    string `json:"last_error,omitempty"`
	TotalSynced  int64  `json:"total_synced"`
	TotalFailed  int64  `json:"total_failed"`
}

type BackupRecord struct {
	ID          string `json:"id"`
	Type        string `json:"type"`   // "full" or "incremental"
	Target      string `json:"target"` // target name
	StartTime   int64  `json:"start_time"`
	EndTime     int64  `json:"end_time"`
	ObjectCount int64  `json:"object_count"`
	TotalSize   int64  `json:"total_size"`
	Status      string `json:"status"` // "running", "completed", "failed"
	Error       string `json:"error,omitempty"`
}

// MultipartUpload is the record of an upload in progress. It has to carry every
// header CreateMultipartUpload accepted, because CompleteMultipartUpload builds
// the object's metadata from this record and the original request is long gone by
// then. A field missing here is a header silently dropped on any object large
// enough to be uploaded in parts.
//
// The record is stored as JSON, so a field added here reads back as its zero value
// on an upload created by an older build, and an older build ignores one it does
// not know. An upload in flight across an upgrade therefore behaves exactly as it
// did before rather than failing.
type MultipartUpload struct {
	UploadID    string `json:"upload_id"`
	Bucket      string `json:"bucket"`
	Key         string `json:"key"`
	ContentType string `json:"content_type"`
	CreatedAt   int64  `json:"created_at"`

	Tags               map[string]string `json:"tags,omitempty"`
	UserMetadata       map[string]string `json:"user_metadata,omitempty"`
	ContentEncoding    string            `json:"content_encoding,omitempty"`
	ContentDisposition string            `json:"content_disposition,omitempty"`
	CacheControl       string            `json:"cache_control,omitempty"`
	ContentLanguage    string            `json:"content_language,omitempty"`
	WebsiteRedirect    string            `json:"website_redirect,omitempty"`

	// The x-amz-object-lock-* headers of the request that started the upload.
	// They used to be dropped, so an object uploaded in parts with a retention
	// or a legal hold ended up with neither.
	LockMode        string `json:"lock_mode,omitempty"`
	LockRetainUntil string `json:"lock_retain_until,omitempty"`
	LockLegalHold   string `json:"lock_legal_hold,omitempty"`

	// SSECustomerKeyMD5 is set when the upload was started with a customer key
	// (SSE-C). Every part and the completion must then carry the same key, and
	// the completed object is sealed with it. Only the key's MD5 is kept.
	SSECustomerKeyMD5 string `json:"ssec_key_md5,omitempty"`
}

type PartInfo struct {
	PartNumber int    `json:"part_number"`
	ETag       string `json:"etag"`
	Size       int64  `json:"size"`
}

type ObjectMeta struct {
	Bucket         string            `json:"bucket"`
	Key            string            `json:"key"`
	ContentType    string            `json:"content_type"`
	ETag           string            `json:"etag"`
	Size           int64             `json:"size"`
	LastModified   int64             `json:"last_modified"`
	Tags           map[string]string `json:"tags,omitempty"`
	VersionID      string            `json:"version_id,omitempty"`
	IsLatest       bool              `json:"is_latest,omitempty"`
	DeleteMarker   bool              `json:"delete_marker,omitempty"`
	LegalHold      bool              `json:"legal_hold,omitempty"`
	RetentionMode  string            `json:"retention_mode,omitempty"`   // "GOVERNANCE" or "COMPLIANCE"
	RetentionUntil int64             `json:"retention_until,omitempty"`  // unix timestamp
	Tier           string            `json:"tier,omitempty"`             // "hot" or "cold", default "hot"
	LastAccessTime int64             `json:"last_access_time,omitempty"` // unix timestamp
	// When an object that came from another site was written there, and the
	// LastModified this holds for: a record written anew has its own time.
	OriginTime    int64 `json:"origin_time,omitempty"`
	OriginArrived int64 `json:"origin_arrived,omitempty"`

	VectorClock json.RawMessage `json:"vector_clock,omitempty"` // vector clock for active-active replication

	// Phase 1: S3-compatible metadata headers
	UserMetadata       map[string]string `json:"user_metadata,omitempty"`
	ContentEncoding    string            `json:"content_encoding,omitempty"`
	ContentDisposition string            `json:"content_disposition,omitempty"`
	CacheControl       string            `json:"cache_control,omitempty"`
	ContentLanguage    string            `json:"content_language,omitempty"`
	PartsCount         int               `json:"parts_count,omitempty"`
	ChecksumSHA256     string            `json:"checksum_sha256,omitempty"`
	ChecksumCRC32      string            `json:"checksum_crc32,omitempty"`
	ChecksumCRC32C     string            `json:"checksum_crc32c,omitempty"`
	ChecksumSHA1       string            `json:"checksum_sha1,omitempty"`
	ChecksumCRC64NVME  string            `json:"checksum_crc64nvme,omitempty"`
	ReplicationStatus  string            `json:"replication_status,omitempty"`
	SSECustomerKeyMD5  string            `json:"ssec_key_md5,omitempty"` // base64(md5(customer key)) for SSE-C objects; key itself never stored
	WebsiteRedirect    string            `json:"website_redirect,omitempty"`
	ContentMD5         string            `json:"content_md5,omitempty"`
	PartBoundaries     []int64           `json:"part_boundaries,omitempty"` // cumulative byte offsets for each part
}

func NewStore(path string) (*Store, error) {
	// InitialMmapSize reserves address space (not memory) up front. bbolt must
	// remap to grow the file, and a remap waits for every open read
	// transaction, so a Raft snapshot dumping a large store stalled every
	// write until it finished, FSM applies included.
	mmap := 1 << 30
	if fi, err := os.Stat(path); err == nil && int(fi.Size())*2 > mmap {
		mmap = int(fi.Size()) * 2
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: 1 * time.Second, InitialMmapSize: mmap})
	if err != nil {
		return nil, fmt.Errorf("open metadata db: %w", err)
	}
	// The file may be new. Its commits are synced, its name is not: a power
	// loss dropped the whole database of a new installation (issue #66).
	if err := durable.SyncDir(filepath.Dir(path)); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sync metadata dir: %w", err)
	}

	s := &Store{db: db}

	// First, before any other write moves the transaction count on.
	if err := verifyStoredFigures(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("check stored usage figures: %w", err)
	}

	// A snapshot restore that did not finish leaves a partial copy of the
	// cluster's metadata. Serving it would silently present a subset of the
	// objects as the whole set, so drop it and start clean: the state is derived
	// from Raft, which installs its snapshot again (issue #46 follow-up). This
	// runs BEFORE the buckets below are created, so they are recreated empty.
	if s.restoreWasInterrupted() {
		slog.Error("metadata: a previous Raft snapshot restore was interrupted, so this node's metadata is incomplete; discarding it and waiting for the cluster to send it again")
		if err := s.clearInterruptedRestore(); err != nil {
			db.Close()
			return nil, fmt.Errorf("clear interrupted restore: %w", err)
		}
	}

	err = db.Update(func(tx *bolt.Tx) error {
		if _, err := tx.CreateBucketIfNotExists(bucketsBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(keysBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(objectsBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(multipartBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(partsBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(policiesBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(objectVersionsBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(lifecycleBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(websitesBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(iamUsersBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(iamGroupsBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(iamPoliciesBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(corsBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(auditBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(notificationBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(replicationQueueBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(replicationStatusBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(backupHistoryBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(versionTagsBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(lambdaTriggersBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(encryptionConfigBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(publicAccessBlockBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(loggingConfigBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(changeLogBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(replicationConfigBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(serverSettingsBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(bucketStoredBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucketIfNotExists(bucketStatsBucket); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("init metadata buckets: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	// Mark the stored-usage figures as kept by this binary up to this
	// point (see storedCleanKey).
	_ = s.db.Update(func(tx *bolt.Tx) error {
		sb := tx.Bucket(bucketStoredBucket)
		if sb == nil {
			return nil
		}
		return sb.Put(storedCleanKey, []byte(strconv.Itoa(tx.ID())))
	})
	return s.db.Close()
}

// storedCleanKey marks, in bucket_stored, the transaction a clean close of
// this version ended on. Bucket names cannot hold a NUL byte, so no bucket's
// figure uses the key.
//
// A version before 5.0.13 never adjusts the figures, so writes it made (a
// node rolled back to it and forward again) were never counted and the
// figures were wrong for good. A crash can leave them behind too. Opening
// clears every figure unless the file ends on this version's own clean close;
// each bucket is then measured again when next used.
var storedCleanKey = []byte("\x00closed-at-tx")

// verifyStoredFigures clears the stored-usage figures unless the last close
// was this version's own, with nothing written since.
func verifyStoredFigures(db *bolt.DB) error {
	return db.Update(func(tx *bolt.Tx) error {
		sb := tx.Bucket(bucketStoredBucket)
		if sb == nil {
			return nil
		}
		marker := sb.Get(storedCleanKey)
		clean := marker != nil && string(marker) == strconv.Itoa(tx.ID()-1)
		if clean {
			return sb.Delete(storedCleanKey)
		}
		if err := tx.DeleteBucket(bucketStoredBucket); err != nil {
			return err
		}
		_, err := tx.CreateBucket(bucketStoredBucket)
		return err
	})
}

// Bucket operations

func (s *Store) CreateBucket(name string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		if b.Get([]byte(name)) != nil {
			return fmt.Errorf("bucket already exists: %s", name)
		}
		// A new bucket starts empty. A write that committed after an earlier
		// bucket of this name was deleted left its record behind, and the new
		// bucket, perhaps another tenant's, served that object as its own.
		if err := dropBucketRecordsTx(tx, name); err != nil {
			return err
		}
		info := BucketInfo{Name: name, CreatedAt: time.Now().UTC()}
		data, err := json.Marshal(info)
		if err != nil {
			return err
		}
		return b.Put([]byte(name), data)
	})
}

// ErrBucketNotEmpty refuses to delete a bucket that holds an object or a
// version.
var ErrBucketNotEmpty = errors.New("bucket not empty")

// IsBucketNotEmpty reports ErrBucketNotEmpty, also when it comes back as text
// from the cluster leader a write was forwarded to.
func IsBucketNotEmpty(err error) bool {
	return err != nil && (errors.Is(err, ErrBucketNotEmpty) || strings.Contains(err.Error(), ErrBucketNotEmpty.Error()))
}

// bucketHoldsDataTx reports whether the bucket has a current object that is not
// a delete marker, or any version: what BucketHasData looks for, read in the
// transaction that is about to remove the bucket's records.
//
// The emptiness check before a bucket delete runs at the node handling the
// request, apart from the delete's own commands. On a cluster a PUT through
// another node can commit in between, and the delete then wiped the record of
// an object its client was told was stored, or left it under a bucket that no
// longer existed. Checked here, in the state machine, every node refuses the
// same delete.
func bucketHoldsDataTx(tx *bolt.Tx, bucket string) bool {
	if ob := tx.Bucket(objectsBucket); ob != nil {
		prefix := []byte(bucket + "/")
		c := ob.Cursor()
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			var meta ObjectMeta
			if json.Unmarshal(v, &meta) == nil && meta.Bucket == bucket && !meta.DeleteMarker {
				return true
			}
		}
	}
	if vb := tx.Bucket(objectVersionsBucket); vb != nil {
		prefix := []byte(bucket + "\x00")
		c := vb.Cursor()
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			var meta ObjectMeta
			if json.Unmarshal(v, &meta) == nil {
				return true
			}
		}
	}
	return false
}

// dropBucketRecordsTx removes every object and version record of a bucket that
// does not exist, with its cached counters.
func dropBucketRecordsTx(tx *bolt.Tx, bucket string) error {
	if ob := tx.Bucket(objectsBucket); ob != nil {
		if err := deletePrefix(ob, []byte(bucket+"/")); err != nil {
			return err
		}
	}
	if vb := tx.Bucket(objectVersionsBucket); vb != nil {
		if err := deletePrefix(vb, []byte(bucket+"\x00")); err != nil {
			return err
		}
	}
	for _, name := range [][]byte{bucketStatsBucket, bucketStoredBucket} {
		if sb := tx.Bucket(name); sb != nil {
			if err := sb.Delete([]byte(bucket)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) DeleteBucket(name string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		if b.Get([]byte(name)) == nil {
			return fmt.Errorf("bucket not found: %s", name)
		}
		if bucketHoldsDataTx(tx, name) {
			return fmt.Errorf("%w: %s", ErrBucketNotEmpty, name)
		}
		if sb := tx.Bucket(bucketStatsBucket); sb != nil {
			sb.Delete([]byte(name))
		}
		if sb := tx.Bucket(bucketStoredBucket); sb != nil {
			if err := sb.Delete([]byte(name)); err != nil {
				return err
			}
		}
		return b.Delete([]byte(name))
	})
}

func (s *Store) GetBucket(name string) (*BucketInfo, error) {
	var info *BucketInfo
	err := s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketsBucket) == nil {
			return errRestoring
		}
		b := tx.Bucket(bucketsBucket)
		data := b.Get([]byte(name))
		if data == nil {
			if restoring(tx) {
				return errRestoring // it may only not be there yet
			}
			return fmt.Errorf("bucket not found: %s", name)
		}
		info = &BucketInfo{}
		return json.Unmarshal(data, info)
	})
	return info, err
}

func (s *Store) ListBuckets() ([]BucketInfo, error) {
	var buckets []BucketInfo
	err := s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketsBucket) == nil {
			return errRestoring
		}
		b := tx.Bucket(bucketsBucket)
		return b.ForEach(func(k, v []byte) error {
			var info BucketInfo
			if err := json.Unmarshal(v, &info); err != nil {
				return err
			}
			buckets = append(buckets, info)
			return nil
		})
	})
	return buckets, err
}

func (s *Store) BucketExists(name string) bool {
	exists := false
	s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketsBucket) == nil {
			return errRestoring
		}
		b := tx.Bucket(bucketsBucket)
		exists = b.Get([]byte(name)) != nil
		return nil
	})
	return exists
}

// Bucket policy operations

func (s *Store) PutBucketPolicy(bucket string, policyJSON []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(policiesBucket)
		return b.Put([]byte(bucket), policyJSON)
	})
}

func (s *Store) GetBucketPolicy(bucket string) ([]byte, error) {
	var policy []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(policiesBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("no policy for bucket: %s", bucket)
		}
		policy = make([]byte, len(data))
		copy(policy, data)
		return nil
	})
	return policy, err
}

func (s *Store) DeleteBucketPolicy(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(policiesBucket)
		return b.Delete([]byte(bucket))
	})
}

// HasPublicReadPolicy reports whether the bucket has any statement granting
// s3:GetObject to everyone. It is a bucket-wide summary, used only to render the
// synthetic AllUsers grant in GetBucketACL, and it deliberately ignores the
// Resource key scope: a policy publishing a single prefix still counts.
//
// It must NEVER decide whether to serve a request. Anonymous read access is a
// per-object question, answered by IsObjectPublicRead, which matches the
// caller's key against the statement's Resource.
func (s *Store) HasPublicReadPolicy(bucket string) bool {
	return s.policyAllowsAnonymous(policyTarget{bucket: bucket, anyKey: true}, "s3:GetObject", nil)
}

// IsObjectPublicRead reports whether the bucket policy lets an anonymous caller
// read this specific object (s3:GetObject). The key is part of the decision: a
// statement scoped to "arn:aws:s3:::bucket/public/*" publishes that prefix and
// nothing else. Evaluating the bucket alone once made every object in a bucket
// with any public-read policy anonymously readable.
func (s *Store) IsObjectPublicRead(bucket, key string, ctx map[string]string) bool {
	return s.IsObjectPublicAction(bucket, key, "s3:GetObject", ctx)
}

// IsObjectPublicAction reports whether the bucket policy lets an anonymous
// caller perform action on the object, for a read other than the object
// itself (s3:GetObjectVersion, s3:GetObjectTagging, ...). Each is its own
// action, as on AWS: a grant of s3:GetObject alone does not cover them.
func (s *Store) IsObjectPublicAction(bucket, key, action string, ctx map[string]string) bool {
	return s.policyAllowsAnonymous(policyTarget{bucket: bucket, key: key}, action, ctx)
}

// IsBucketPublicList reports whether the bucket policy lets an anonymous caller
// list the bucket's contents (s3:ListBucket). This is deliberately separate from
// IsObjectPublicRead: listing a bucket and reading its objects are different
// permissions in S3, and a policy that grants only one must not imply the other.
func (s *Store) IsBucketPublicList(bucket string, ctx map[string]string) bool {
	return s.policyAllowsAnonymous(policyTarget{bucket: bucket}, "s3:ListBucket", ctx)
}

// policyAllowsAnonymous evaluates the bucket policy for an unsigned (anonymous)
// request. It implements the parts of AWS policy evaluation that decide public
// access: an explicit Deny always wins, the principal must be the wildcard "*"
// (in any of the spellings AWS accepts), the action must match, and the resource
// must refer to this bucket. Public Access Block, if configured, overrides the
// policy and blocks anonymous access outright.
//
// ctx carries the request's condition keys (aws:SourceIp, s3:prefix, ...). A
// statement's Condition used to be dropped while parsing, so a conditional
// Allow granted to everyone: a grant limited to one IP range made the object
// public to the internet. Conditions are now evaluated with the same code IAM
// policies use. When one cannot be decided, because ctx lacks the key or the
// operator is not implemented, an Allow does not grant and a Deny still blocks.
func (s *Store) policyAllowsAnonymous(target policyTarget, action string, ctx map[string]string) bool {
	bucket := target.bucket
	// A bucket with Public Access Block enabled is never anonymously accessible,
	// regardless of what its policy says — that is the point of the setting, which
	// was previously stored and reported but never actually enforced.
	if pab, err := s.GetPublicAccessBlock(bucket); err == nil && pab != nil {
		if pab.BlockPublicPolicy || pab.RestrictPublicBuckets {
			return false
		}
	}

	policyJSON, err := s.GetBucketPolicy(bucket)
	if err != nil {
		return false
	}
	var policy bucketPolicyDoc
	if err := json.Unmarshal(policyJSON, &policy); err != nil {
		return false
	}

	allowed := false
	for _, stmt := range policy.Statement {
		deny := strings.EqualFold(stmt.Effect, "Deny")
		if deny {
			// A Deny is matched the way BucketPolicyDenies matches it, with
			// NotPrincipal, NotAction and NotResource. Matching Principal,
			// Action and Resource only skipped every Deny written with a Not
			// form, so "Deny s3:GetObject NotResource b/public/*" stopped
			// signed callers and let anonymous ones read b/secret.txt.
			if !denyStatementCovers(stmt, target, action, "") {
				continue
			}
		} else {
			// An Allow written with NotResource, NotAction or NotPrincipal
			// grants nothing here, where AWS would grant. That is kept on
			// purpose: reading those forms now would make buckets public after
			// an upgrade without anyone changing their policy.
			if !isAnonymousPrincipal(stmt.Principal) {
				continue
			}
			if !matchesPolicyAction(stmt.Action, action) {
				continue
			}
			if !policyResourceCovers(stmt.Resource, target) {
				continue
			}
		}
		if len(stmt.Condition) > 0 {
			conds := make(map[string]map[string][]string, len(stmt.Condition))
			for op, kvs := range stmt.Condition {
				conds[op] = make(map[string][]string, len(kvs))
				for k, v := range kvs {
					conds[op][k] = v
				}
			}
			ok, determined := iam.ConditionsHold(conds, ctx)
			if !determined {
				if strings.EqualFold(stmt.Effect, "Deny") {
					return false
				}
				continue
			}
			if !ok {
				continue
			}
		}
		// Explicit Deny wins over any Allow, exactly as in AWS.
		if strings.EqualFold(stmt.Effect, "Deny") {
			return false
		}
		if strings.EqualFold(stmt.Effect, "Allow") {
			allowed = true
		}
	}
	return allowed
}

// BucketPolicyDenies reports whether the bucket policy denies a signed
// request: a Deny statement whose Principal is everyone ("*") or names this
// user covers the action and the object (key "" for the bucket itself), and
// its conditions hold or cannot be decided.
//
// Bucket policies used to be read for anonymous requests only, so a Deny in
// one (deny without TLS, outside an address range, deny delete) did nothing
// for any user with a key, although policies copied from AWS rely on it.
func (s *Store) BucketPolicyDenies(bucket, key, action, user string, ctx map[string]string) bool {
	policyJSON, err := s.GetBucketPolicy(bucket)
	if err != nil || len(policyJSON) == 0 {
		return false
	}
	var policy bucketPolicyDoc
	if err := json.Unmarshal(policyJSON, &policy); err != nil {
		// Refused when it was stored (ValidateBucketPolicy); one stored by an
		// earlier version is reported, since none of its Denies apply.
		warnUnreadablePolicy(bucket, err)
		return false
	}
	target := policyTarget{bucket: bucket, key: key}
	for _, stmt := range policy.Statement {
		if !strings.EqualFold(stmt.Effect, "Deny") {
			continue
		}
		if !denyStatementCovers(stmt, target, action, user) {
			continue
		}
		if len(stmt.Condition) > 0 {
			conds := make(map[string]map[string][]string, len(stmt.Condition))
			for op, kvs := range stmt.Condition {
				conds[op] = make(map[string][]string, len(kvs))
				for k, v := range kvs {
					conds[op][k] = v
				}
			}
			holds, supported := iam.ConditionsHoldMissingFalse(conds, ctx)
			if !supported {
				warnUnsupportedPolicyCondition(bucket)
				continue
			}
			if !holds {
				continue
			}
		}
		return true
	}
	return false
}

// denyStatementCovers reports whether a Deny statement names the caller, the
// action and the target, ignoring its Condition. user is the IAM user name,
// "" for an anonymous request. It is shared by the signed and the anonymous
// evaluation so that both read NotPrincipal, NotAction and NotResource alike.
func denyStatementCovers(stmt policyStatement, target policyTarget, action, user string) bool {
	// Who: Principal names everyone or this user, or NotPrincipal names
	// everyone except this user. An anonymous caller is never named by a
	// NotPrincipal other than "*".
	switch {
	case stmt.NotPrincipal != nil:
		if isAnonymousPrincipal(stmt.NotPrincipal) || principalNamesUser(stmt.NotPrincipal, user) {
			return false
		}
	case !isAnonymousPrincipal(stmt.Principal) && !principalNamesUser(stmt.Principal, user):
		return false
	}
	switch {
	case stmt.NotAction != nil:
		if matchesPolicyAction(stmt.NotAction, action) {
			return false
		}
	case !matchesPolicyAction(stmt.Action, action):
		return false
	}
	switch {
	case stmt.NotResource != nil:
		if policyResourceCovers(stmt.NotResource, target) {
			return false
		}
	case !policyResourceCovers(stmt.Resource, target):
		return false
	}
	return true
}

var unsupportedConditionWarned sync.Map

// warnUnsupportedPolicyCondition logs, once per bucket, that a Deny in its
// policy uses a condition operator VaultS3 does not implement and is ignored
// for signed requests.
func warnUnsupportedPolicyCondition(bucket string) {
	if _, seen := unsupportedConditionWarned.LoadOrStore(bucket, true); !seen {
		slog.Warn("a Deny in this bucket's policy uses a condition operator VaultS3 does not support; it does not apply to signed requests", "bucket", bucket)
	}
}

// principalNamesUser reports whether a statement's Principal names this IAM
// user: its name, or an IAM user ARN ending in user/<name>.
func principalNamesUser(principal interface{}, user string) bool {
	if user == "" {
		return false
	}
	var names []string
	switch p := principal.(type) {
	case string:
		names = []string{p}
	case map[string]interface{}:
		for k, v := range p {
			if strings.EqualFold(k, "AWS") {
				names = append(names, policyStringList(v)...)
			}
		}
	default:
		names = policyStringList(p)
	}
	for _, n := range names {
		if n == user || strings.HasSuffix(n, ":user/"+user) {
			return true
		}
	}
	return false
}

// isAnonymousPrincipal reports whether a statement's Principal is the "everyone"
// wildcard. AWS accepts several spellings, all of which must work:
//
//	"Principal": "*"
//	"Principal": {"AWS": "*"}
//	"Principal": {"AWS": ["*"]}
//
// A principal naming a specific account, user, or service is NOT public and must
// never match here, or a scoped policy would open the bucket to the world.
func isAnonymousPrincipal(principal interface{}) bool {
	switch p := principal.(type) {
	case string:
		return p == "*"
	case []interface{}:
		for _, v := range p {
			if s, ok := v.(string); ok && s == "*" {
				return true
			}
		}
	case map[string]interface{}:
		// Only the "AWS" principal type can be the everyone wildcard. Service and
		// CanonicalUser principals are never anonymous public access.
		for key, v := range p {
			if !strings.EqualFold(key, "AWS") {
				continue
			}
			for _, s := range policyStringList(v) {
				if s == "*" {
					return true
				}
			}
		}
	}
	return false
}

// matchesPolicyAction reports whether the statement's Action covers the wanted
// action, honouring wildcards such as "s3:*" and "s3:Get*". Case is ignored,
// as in identity policies and on AWS.
func matchesPolicyAction(actions interface{}, want string) bool {
	for _, pattern := range policyStringList(actions) {
		if iam.MatchAction(pattern, want) {
			return true
		}
	}
	return false
}

// s3ARNPrefix is the fixed part of an S3 resource ARN. S3 ARNs carry no region
// or account, so everything after it is "<bucket>" or "<bucket>/<key>".
const s3ARNPrefix = "arn:aws:s3:::"

// policyTarget is what a statement's Resource is matched against: one object, or
// the bucket itself for a bucket-level action such as s3:ListBucket.
type policyTarget struct {
	bucket string
	// key is the object the caller asked for, empty for a bucket-level action.
	key string
	// anyKey matches any object in the bucket regardless of the Resource's key
	// scope. It answers the display-only "is this bucket public at all", and must
	// never be set when deciding whether to serve a request.
	anyKey bool
}

// arn renders the target as the ARN a policy Resource would name it by.
func (t policyTarget) arn() string {
	if t.key == "" {
		return s3ARNPrefix + t.bucket
	}
	return s3ARNPrefix + t.bucket + "/" + t.key
}

// coveredBy reports whether one Resource pattern refers to this target. The full
// ARN is compared, key included, so "arn:aws:s3:::b/public/*" covers b/public/x
// and not b/secret/x. "arn:aws:s3:::b/*" covers the objects only, as on AWS: a
// bucket-level action such as s3:ListBucket needs "arn:aws:s3:::b" as well.
func (t policyTarget) coveredBy(pattern string) bool {
	if pattern == "*" {
		return true
	}
	if !strings.HasPrefix(pattern, s3ARNPrefix) {
		return false
	}
	if t.anyKey {
		return iam.MatchWildcard(bucketPatternFromARN(pattern), t.bucket)
	}
	return iam.MatchWildcard(pattern, t.arn())
}

// policyResourceCovers reports whether a statement's Resource refers to the
// target. Without this check a policy written for a different bucket, or for a
// different prefix of this one, would apply here.
//
// A statement with no Resource covers nothing. Resource is required in an S3
// bucket policy, and treating a missing one as "everything" turned a malformed
// policy into a grant.
func policyResourceCovers(resources interface{}, target policyTarget) bool {
	for _, pattern := range policyStringList(resources) {
		if target.coveredBy(pattern) {
			return true
		}
	}
	return false
}

// bucketPatternFromARN extracts the bucket portion of an S3 resource ARN, so
// "arn:aws:s3:::photos/*" yields "photos". It answers only the bucket-wide
// question: use the full ARN for anything that authorizes a request.
func bucketPatternFromARN(pattern string) string {
	rest := strings.TrimPrefix(pattern, s3ARNPrefix)
	if i := strings.Index(rest, "/"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// policyStringList normalises a policy field that may be a single string or a
// list of strings into a slice.
func policyStringList(v interface{}) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []interface{}:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// Bucket quota operations

func (s *Store) UpdateBucketQuota(name string, maxSizeBytes, maxObjects int64) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		data := b.Get([]byte(name))
		if data == nil {
			return fmt.Errorf("bucket not found: %s", name)
		}
		var info BucketInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return err
		}
		info.MaxSizeBytes = maxSizeBytes
		info.MaxObjects = maxObjects
		updated, err := json.Marshal(info)
		if err != nil {
			return err
		}
		return b.Put([]byte(name), updated)
	})
}

// SetBucketDurability records a bucket's erasure-coding and replica-count
// overrides. A nil value clears that override so the bucket follows the server
// default again (issue #39).
//
// Only future writes are affected. Objects already stored keep the layout they
// were written with, which is safe because reads detect an object's format from
// the object itself rather than from this setting.
func (s *Store) SetBucketDurability(name string, erasure *bool, replicas *int) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		data := b.Get([]byte(name))
		if data == nil {
			return fmt.Errorf("bucket not found: %s", name)
		}
		var info BucketInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return err
		}
		info.ErasureEnabled = erasure
		info.ReplicaCount = replicas
		updated, err := json.Marshal(info)
		if err != nil {
			return err
		}
		return b.Put([]byte(name), updated)
	})
}

// BucketDurability resolves a bucket's protection settings against the server
// defaults. An unknown bucket simply gets the defaults, so callers on the write
// path never have to special-case a missing bucket.
func (s *Store) BucketDurability(name string, defaultErasure bool, defaultReplicas int) Durability {
	d := Durability{ErasureEnabled: defaultErasure, ReplicaCount: defaultReplicas}
	info, err := s.GetBucket(name)
	if err != nil || info == nil {
		return d
	}
	if info.ErasureEnabled != nil {
		d.ErasureEnabled = *info.ErasureEnabled
		d.ErasureExplicit = true
	}
	if info.ReplicaCount != nil && *info.ReplicaCount > 0 {
		d.ReplicaCount = *info.ReplicaCount
		d.ReplicaExplicit = true
	}
	return d
}

// Access key operations

func (s *Store) CreateAccessKey(key AccessKey) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(keysBucket)
		data, err := json.Marshal(key)
		if err != nil {
			return err
		}
		return b.Put([]byte(key.AccessKey), data)
	})
}

func (s *Store) GetAccessKey(accessKey string) (*AccessKey, error) {
	var key *AccessKey
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(keysBucket)
		data := b.Get([]byte(accessKey))
		if data == nil {
			return fmt.Errorf("access key not found")
		}
		key = &AccessKey{}
		return json.Unmarshal(data, key)
	})
	return key, err
}

func (s *Store) ListAccessKeys() ([]AccessKey, error) {
	var keys []AccessKey
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(keysBucket)
		return b.ForEach(func(k, v []byte) error {
			var key AccessKey
			if err := json.Unmarshal(v, &key); err != nil {
				return err
			}
			keys = append(keys, key)
			return nil
		})
	})
	return keys, err
}

func (s *Store) DeleteAccessKey(accessKey string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(keysBucket)
		return b.Delete([]byte(accessKey))
	})
}

// Object metadata operations

func objectMetaKey(bucket, key string) []byte {
	return []byte(bucket + "/" + key)
}

func (s *Store) PutObjectMeta(meta ObjectMeta) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return putObjectMetaTx(tx, meta)
	})
}

// PutObjectMetaBatch writes several records in ONE transaction, which is one
// fsync for the whole batch instead of one per object. Records are applied in
// slice order, so a batch holding two writes of the same key ends in the same
// state as applying them one at a time.
//
// This exists for the Raft FSM: it receives committed entries in batches, and
// giving each its own transaction made clustered ingest cost one fsync per
// object on every node (issue #50). The batch is atomic, so a caller that needs
// per-record error attribution must fall back to PutObjectMeta on failure.
func (s *Store) PutObjectMetaBatch(metas []ObjectMeta) error {
	if len(metas) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		for i := range metas {
			if err := putObjectMetaTx(tx, metas[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func putObjectMetaTx(tx *bolt.Tx, meta ObjectMeta) error {
	b := tx.Bucket(objectsBucket)
	key := objectMetaKey(meta.Bucket, meta.Key)
	// Read the prior meta (if any) so we can adjust the cached bucket
	// counters by the delta rather than re-walking the filesystem.
	prior := getObjectMetaTx(b, key)
	if prior != nil && versionIsOlder(meta.VersionID, prior.VersionID) {
		// A version older than the current one never takes the key: the
		// highest ID is current (see versionIsOlder).
		return nil
	}
	if versionOrdering.Load() && meta.VersionID != prior.versionIDOr("") {
		if _, timed := VersionIDTime(meta.VersionID); timed {
			// The pointer follows the decision PutObjectVersion made: a
			// version it stored as noncurrent (a higher one is flagged
			// latest) does not take the key either, or GET served one
			// version while the listing called another current.
			if data := tx.Bucket(objectVersionsBucket).Get(versionKey(meta.Bucket, meta.Key, meta.VersionID)); data != nil {
				var rec ObjectMeta
				if json.Unmarshal(data, &rec) == nil && !rec.IsLatest {
					return nil
				}
			}
		}
	}
	oSize, oCount := metaWeight(prior)
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := b.Put(key, data); err != nil {
		return err
	}
	ps, pc := pointerStoredWeight(prior)
	ns, nc := pointerStoredWeight(&meta)
	if err := adjustStoredTx(tx, meta.Bucket, ns-ps, nc-pc); err != nil {
		return err
	}
	nSize, nCount := metaWeight(&meta)
	return adjustBucketStatsTx(tx, meta.Bucket, nSize-oSize, nCount-oCount)
}

// GetObjectMetaConsistent is GetObjectMeta on a single node (no cluster, no
// barrier). DistributedStore overrides it to add a barrier-on-miss (issue #37).
func (s *Store) GetObjectMetaConsistent(bucket, key string) (*ObjectMeta, error) {
	return s.GetObjectMeta(bucket, key)
}

// ErrRecordNotFound means there is no such object or version, as opposed to any
// other error, after which nobody can tell.
var ErrRecordNotFound = errors.New("record not found")

// notFound is an ErrRecordNotFound with its own message.
type notFound string

func (e notFound) Error() string        { return string(e) }
func (e notFound) Is(target error) bool { return target == ErrRecordNotFound }

// restoring reports a snapshot restore under way. It empties the buckets and
// fills them in many steps, so a record not found may only not be there yet.
func restoring(tx *bolt.Tx) bool {
	b := tx.Bucket(restoreStateBucket)
	return b != nil && b.Get(restoreInProgressKey) != nil
}

// errRestoring: whether the record exists cannot be told before that is done.
var errRestoring = fmt.Errorf("%w: it is being restored from a snapshot", ErrShardUnavailable)

func (s *Store) GetObjectMeta(bucket, key string) (*ObjectMeta, error) {
	var meta *ObjectMeta
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectsBucket)
		if b == nil {
			return errRestoring
		}
		data := b.Get(objectMetaKey(bucket, key))
		if data == nil {
			if restoring(tx) {
				return errRestoring
			}
			return notFound(fmt.Sprintf("object metadata not found: %s/%s", bucket, key))
		}
		meta = &ObjectMeta{}
		return json.Unmarshal(data, meta)
	})
	return meta, err
}

// HasObjectMetadata reports whether this store holds any object metadata at all.
// It reads one key, so it is cheap on a store with millions of records.
//
// It exists for the metadata sharding guard: a cluster that already holds object
// metadata in its control group cannot simply be switched to sharded, because
// the records would stay where nothing reads them any more (issue #50).
func (s *Store) HasObjectMetadata() (bool, error) {
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		k, _ := tx.Bucket(objectsBucket).Cursor().First()
		found = k != nil
		return nil
	})
	return found, err
}

func (s *Store) DeleteObjectMeta(bucket, key string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectsBucket)
		k := objectMetaKey(bucket, key)
		prior := getObjectMetaTx(b, k)
		oSize, oCount := metaWeight(prior)
		if err := b.Delete(k); err != nil {
			return err
		}
		ps, pc := pointerStoredWeight(prior)
		if err := adjustStoredTx(tx, bucket, -ps, -pc); err != nil {
			return err
		}
		return adjustBucketStatsTx(tx, bucket, -oSize, -oCount)
	})
}

// BucketStat is a cached per-bucket size + object count, maintained incrementally
// on writes so the dashboard never has to walk the filesystem.
type BucketStat struct {
	Size  int64 `json:"size"`
	Count int64 `json:"count"`
}

// metaWeight is an object's contribution to its bucket's counters. Delete markers
// (and missing objects) contribute nothing.
func metaWeight(m *ObjectMeta) (size, count int64) {
	if m == nil || m.DeleteMarker {
		return 0, 0
	}
	return m.Size, 1
}

func getObjectMetaTx(b *bolt.Bucket, key []byte) *ObjectMeta {
	data := b.Get(key)
	if data == nil {
		return nil
	}
	m := &ObjectMeta{}
	if json.Unmarshal(data, m) != nil {
		return nil
	}
	return m
}

// adjustBucketStatsTx applies a delta to a bucket's cached counters — but only
// once a baseline exists (set by SetBucketStats during the one-time backfill).
// Before backfill there is no entry, so deltas are skipped and the first read
// computes the true total via a single walk; afterwards every write is O(1).
func adjustBucketStatsTx(tx *bolt.Tx, bucket string, dSize, dCount int64) error {
	if dSize == 0 && dCount == 0 {
		return nil
	}
	sb := tx.Bucket(bucketStatsBucket)
	if sb == nil {
		return nil
	}
	data := sb.Get([]byte(bucket))
	if data == nil {
		return nil // no baseline yet; backfill will seed it
	}
	var st BucketStat
	if json.Unmarshal(data, &st) != nil {
		return nil
	}
	st.Size += dSize
	st.Count += dCount
	if st.Size < 0 {
		st.Size = 0
	}
	if st.Count < 0 {
		st.Count = 0
	}
	out, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return sb.Put([]byte(bucket), out)
}

// BackfillBucketStats computes a bucket's true size/count from the metadata index
// (the latest-pointer entries in the objects bucket) and seeds the cached counter,
// all in a single transaction so no concurrent write is lost between the walk and
// the seed. This is correct for versioned, compressed, and encrypted buckets,
// unlike an engine filesystem walk (which sees on-disk bytes and skips .vs/).
func (s *Store) BackfillBucketStats(bucket string) (BucketStat, error) {
	var st BucketStat
	err := s.db.Update(func(tx *bolt.Tx) error {
		ob := tx.Bucket(objectsBucket)
		if ob == nil {
			return nil
		}
		bp := []byte(bucket + "/")
		c := ob.Cursor()
		for k, v := c.Seek(bp); k != nil && bytes.HasPrefix(k, bp); k, v = c.Next() {
			var m ObjectMeta
			if json.Unmarshal(v, &m) != nil || m.Bucket != bucket {
				continue
			}
			sz, cnt := metaWeight(&m)
			st.Size += sz
			st.Count += cnt
		}
		sb, err := tx.CreateBucketIfNotExists(bucketStatsBucket)
		if err != nil {
			return err
		}
		out, err := json.Marshal(st)
		if err != nil {
			return err
		}
		return sb.Put([]byte(bucket), out)
	})
	return st, err
}

// BucketStats returns the cached counters for a bucket. found=false means it has
// not been backfilled yet (the caller should compute + SetBucketStats once).
func (s *Store) BucketStats(bucket string) (stat BucketStat, found bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		sb := tx.Bucket(bucketStatsBucket)
		if sb == nil {
			return nil
		}
		data := sb.Get([]byte(bucket))
		if data == nil {
			return nil
		}
		found = true
		return json.Unmarshal(data, &stat)
	})
	return stat, found, err
}

// SetBucketStats stores the absolute counters for a bucket (used by the one-time
// backfill that seeds the baseline from a filesystem walk).
func (s *Store) SetBucketStats(bucket string, stat BucketStat) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		sb := tx.Bucket(bucketStatsBucket)
		if sb == nil {
			return nil
		}
		data, err := json.Marshal(stat)
		if err != nil {
			return err
		}
		return sb.Put([]byte(bucket), data)
	})
}

// UpdateLastAccess updates the last access time on an object's metadata.
func (s *Store) UpdateLastAccess(bucket, key string) {
	s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectsBucket)
		data := b.Get(objectMetaKey(bucket, key))
		if data == nil {
			return nil
		}
		var meta ObjectMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			return nil
		}
		meta.LastAccessTime = time.Now().Unix()
		updated, _ := json.Marshal(meta)
		return b.Put(objectMetaKey(bucket, key), updated)
	})
}

// AccessUpdater batches last-access time updates and flushes to BoltDB periodically.
type AccessUpdater struct {
	store    accessBatchWriter
	mu       sync.Mutex
	dirty    map[string]int64
	interval time.Duration
}

// accessBatchWriter is a store that can stamp a whole batch of last-access times
// at once. *Store does it in one transaction; a store that routes to metadata
// shards does it per record, since the records are in different Raft groups.
type accessBatchWriter interface {
	updateLastAccessBatch(stamps map[string]int64)
}

// NewAccessUpdater creates an updater that flushes every flushInterval.
func NewAccessUpdater(store StoreAPI, flushInterval time.Duration) *AccessUpdater {
	u := &AccessUpdater{
		dirty:    make(map[string]int64),
		interval: flushInterval,
	}
	if w, ok := store.(accessBatchWriter); ok {
		u.store = w
	} else {
		u.store = perKeyAccessWriter{store: store}
	}
	return u
}

// perKeyAccessWriter stamps records one at a time, for a store that cannot do it
// in one transaction because the records are not all in one place.
type perKeyAccessWriter struct{ store StoreAPI }

func (p perKeyAccessWriter) updateLastAccessBatch(stamps map[string]int64) {
	for composite := range stamps {
		bucket, key, ok := splitAccessKey(composite)
		if !ok {
			continue
		}
		p.store.UpdateLastAccess(bucket, key)
	}
}

// splitAccessKey undoes the bucket+key packing MarkAccess does.
func splitAccessKey(composite string) (bucket, key string, ok bool) {
	parts := strings.SplitN(composite, "\x00", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// MarkAccess records an access without writing to BoltDB.
func (u *AccessUpdater) MarkAccess(bucket, key string) {
	now := time.Now().Unix()
	u.mu.Lock()
	u.dirty[bucket+"\x00"+key] = now
	u.mu.Unlock()
}

// Flush writes all pending updates to BoltDB in a single transaction.
func (u *AccessUpdater) Flush() {
	u.mu.Lock()
	if len(u.dirty) == 0 {
		u.mu.Unlock()
		return
	}
	snapshot := u.dirty
	u.dirty = make(map[string]int64)
	u.mu.Unlock()

	u.store.updateLastAccessBatch(snapshot)
}

// updateLastAccessBatch stamps every pending record in one transaction, which is
// one fsync for the whole flush rather than one per object.
func (s *Store) updateLastAccessBatch(snapshot map[string]int64) {
	s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectsBucket)
		for compositeKey, ts := range snapshot {
			parts := strings.SplitN(compositeKey, "\x00", 2)
			if len(parts) != 2 {
				continue
			}
			dbKey := objectMetaKey(parts[0], parts[1])
			data := b.Get(dbKey)
			if data == nil {
				continue
			}
			var meta ObjectMeta
			if err := json.Unmarshal(data, &meta); err != nil {
				continue
			}
			meta.LastAccessTime = ts
			updated, err := json.Marshal(meta)
			if err != nil {
				continue
			}
			b.Put(dbKey, updated)
		}
		return nil
	})
}

// Run starts the background flush loop. Cancel ctx to stop.
func (u *AccessUpdater) Run(ctx context.Context) {
	ticker := time.NewTicker(u.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			u.Flush()
		case <-ctx.Done():
			u.Flush()
			return
		}
	}
}

// SetObjectTier updates the storage tier for an object.
func (s *Store) SetObjectTier(bucket, key, tier string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectsBucket)
		data := b.Get(objectMetaKey(bucket, key))
		if data == nil {
			return fmt.Errorf("object not found")
		}
		var meta ObjectMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			return err
		}
		meta.Tier = tier
		updated, _ := json.Marshal(meta)
		return b.Put(objectMetaKey(bucket, key), updated)
	})
}

// Prewarm reads the database file once, sequentially, so that the pages bolt
// mmaps are already in the OS page cache. Bolt walks a bucket in key order,
// which on a cold cache is one random 4K read per leaf page: a 600 MB store on a
// spinning disk took over five minutes to scan at startup, while the same scan
// against a warm cache takes seconds. A sequential read of the whole file is
// bounded by disk bandwidth instead of seek time. Read-only; the returned size
// is what was read.
func (s *Store) Prewarm() (int64, error) {
	f, err := os.Open(s.db.Path())
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return io.CopyBuffer(io.Discard, f, make([]byte, 1<<20))
}

// IterateAllObjects scans all object metadata entries.
// The callback receives bucket, key, and metadata. Return false to stop iteration.
// ErrStopIteration is what IterateAllObjects returns when the callback asked it
// to stop. Callers test for it with errors.Is; it is not a failure.
var ErrStopIteration = errors.New("iteration stopped by callback")

func (s *Store) IterateAllObjects(fn func(bucket, key string, meta ObjectMeta) bool) error {
	return s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(objectsBucket) == nil {
			return errRestoring
		}
		b := tx.Bucket(objectsBucket)
		return b.ForEach(func(k, v []byte) error {
			var meta ObjectMeta
			if err := json.Unmarshal(v, &meta); err != nil {
				return nil // skip corrupt entries
			}
			parts := strings.SplitN(string(k), "/", 2)
			if len(parts) != 2 {
				return nil
			}
			if !fn(parts[0], parts[1], meta) {
				return ErrStopIteration
			}
			return nil
		})
	})
}

// Multipart upload operations

func (s *Store) CreateMultipartUpload(upload MultipartUpload) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(multipartBucket)
		data, err := json.Marshal(upload)
		if err != nil {
			return err
		}
		return b.Put([]byte(upload.UploadID), data)
	})
}

func (s *Store) GetMultipartUpload(uploadID string) (*MultipartUpload, error) {
	var upload *MultipartUpload
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(multipartBucket)
		data := b.Get([]byte(uploadID))
		if data == nil {
			return notFound("multipart upload not found: " + uploadID)
		}
		upload = &MultipartUpload{}
		return json.Unmarshal(data, upload)
	})
	return upload, err
}

func (s *Store) DeleteMultipartUpload(uploadID string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(multipartBucket)
		if err := b.Delete([]byte(uploadID)); err != nil {
			return err
		}
		// Also delete all parts for this upload
		return deletePrefix(tx.Bucket(partsBucket), []byte(uploadID+"/"))
	})
}

func (s *Store) PutPart(uploadID string, part PartInfo) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(partsBucket)
		data, err := json.Marshal(part)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("%s/%05d", uploadID, part.PartNumber)
		return b.Put([]byte(key), data)
	})
}

func (s *Store) ListParts(uploadID string) ([]PartInfo, error) {
	var parts []PartInfo
	prefix := []byte(uploadID + "/")
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(partsBucket)
		c := b.Cursor()
		for k, v := c.Seek(prefix); k != nil && len(k) >= len(prefix) && string(k[:len(prefix)]) == string(prefix); k, v = c.Next() {
			var part PartInfo
			if err := json.Unmarshal(v, &part); err != nil {
				return err
			}
			parts = append(parts, part)
		}
		return nil
	})
	return parts, err
}

func (s *Store) ListMultipartUploads(bucket string) ([]MultipartUpload, error) {
	var uploads []MultipartUpload
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(multipartBucket)
		return b.ForEach(func(k, v []byte) error {
			var u MultipartUpload
			if err := json.Unmarshal(v, &u); err != nil {
				return nil
			}
			if u.Bucket == bucket {
				uploads = append(uploads, u)
			}
			return nil
		})
	})
	return uploads, err
}

func (s *Store) PutBucketTags(bucket string, tags map[string]string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("bucket not found: %s", bucket)
		}
		var info BucketInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return err
		}
		info.Tags = tags
		updated, err := json.Marshal(info)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), updated)
	})
}

func (s *Store) GetBucketTags(bucket string) (map[string]string, error) {
	var tags map[string]string
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("bucket not found: %s", bucket)
		}
		var info BucketInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return err
		}
		tags = info.Tags
		return nil
	})
	return tags, err
}

func (s *Store) DeleteBucketTags(bucket string) error {
	return s.PutBucketTags(bucket, nil)
}

// deletePrefix removes every key that starts with prefix. It collects the keys
// first and deletes after the walk, because bbolt does not promise a cursor
// stays valid across a delete: once a leaf has been materialised as a node in
// the same transaction, a delete shifts the next key into the cursor's slot and
// Next() then skips it, leaving about half the records behind.
func deletePrefix(b *bolt.Bucket, prefix []byte) error {
	var keys [][]byte
	c := b.Cursor()
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
		keys = append(keys, append([]byte(nil), k...))
	}
	for _, k := range keys {
		if err := b.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) DeleteBucketObjectMeta(bucket string) error {
	return s.deleteBucketObjectMeta(bucket, false, 0, 0)
}

// DeleteEmptyBucketObjectMeta is DeleteBucketObjectMeta as the cluster's state
// machine applies it for a bucket delete: it refuses a bucket that still holds
// an object or a version (see bucketHoldsDataTx). The emptiness check before it
// ran on the node handling the request, and a PUT committed through another
// node since had its record wiped although its client was told it was stored.
// On a single node the bucket delete keeps writes out itself
// (storage.LockBucketDelete).
func (s *Store) DeleteEmptyBucketObjectMeta(bucket string) error {
	return s.deleteBucketObjectMeta(bucket, true, 0, 0)
}

func (s *Store) deleteBucketObjectMeta(bucket string, onlyEmpty bool, markAt, created int64) error {
	prefix := []byte(bucket + "/")
	return s.db.Update(func(tx *bolt.Tx) error {
		if onlyEmpty && bucketHoldsDataTx(tx, bucket) {
			return fmt.Errorf("%w: %s", ErrBucketNotEmpty, bucket)
		}
		if markAt != 0 {
			if err := markBucketDeleteCheckedTx(tx, bucket, markAt, created); err != nil {
				return err
			}
		}
		if err := deletePrefix(tx.Bucket(objectsBucket), prefix); err != nil {
			return err
		}
		// Measured again, from the versions that remain, when next needed.
		if sb := tx.Bucket(bucketStoredBucket); sb != nil {
			if err := sb.Delete([]byte(bucket)); err != nil {
				return err
			}
		}
		// All objects gone → reset the cached counters to zero.
		if sb := tx.Bucket(bucketStatsBucket); sb != nil {
			if data, _ := json.Marshal(BucketStat{}); data != nil {
				sb.Put([]byte(bucket), data)
			}
		}
		return nil
	})
}

// Bucket versioning operations

func (s *Store) SetBucketVersioning(bucket, status string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("bucket not found: %s", bucket)
		}
		var info BucketInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return err
		}
		info.Versioning = status
		updated, err := json.Marshal(info)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), updated)
	})
}

// SetBucketObjectLockEnabled marks a bucket as object-lock enabled. Object lock
// requires versioning, so callers enable versioning alongside this.
func (s *Store) SetBucketObjectLockEnabled(bucket string, enabled bool) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("bucket not found: %s", bucket)
		}
		var info BucketInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return err
		}
		info.ObjectLockEnabled = enabled
		updated, err := json.Marshal(info)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), updated)
	})
}

// SetBucketDefaultRetention sets the default object retention for a bucket.
// Only an object lock configuration sets one, so it also marks the bucket
// object-lock enabled. On a cluster this is the replicated way to set that
// flag (see DistributedStore.SetBucketObjectLockEnabled).
func (s *Store) SetBucketDefaultRetention(bucket, mode string, days int) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketsBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("bucket not found: %s", bucket)
		}
		var info BucketInfo
		if err := json.Unmarshal(data, &info); err != nil {
			return err
		}
		info.DefaultRetentionMode = mode
		info.DefaultRetentionDays = days
		info.ObjectLockEnabled = true
		updated, err := json.Marshal(info)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), updated)
	})
}

func (s *Store) GetBucketVersioning(bucket string) (string, error) {
	info, err := s.GetBucket(bucket)
	if err != nil {
		return "", err
	}
	return info.Versioning, nil
}

// Object version operations
// Key format in object_versions bucket: {bucket}\x00{key}\x00{versionID}

func versionKey(bucket, key, versionID string) []byte {
	return []byte(bucket + "\x00" + key + "\x00" + versionID)
}

func versionPrefix(bucket, key string) []byte {
	return []byte(bucket + "\x00" + key + "\x00")
}

// PutObjectVersion stores a version. A version stored as the latest demotes any
// other version of the key still marked latest, in the same transaction.
//
// Demoting used to be the caller's job: read the current latest, then write it
// back demoted. On a cluster that read is this node's copy, which can lag the
// leader by a write, so two quick writes of one key through a follower both
// found no newer latest and the key ended with two latest versions. Here the
// demotion is part of the applied command, so every node does it the same way.
func (s *Store) PutObjectVersion(meta ObjectMeta) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectVersionsBucket)
		if meta.IsLatest && versionOrdering.Load() {
			// A version already marked latest with a higher ID, whose writer
			// has not yet pointed the key at it, wins too: deciding by the
			// pointer alone let two interleaved writers leave the pointer on
			// one version and the latest flag on the other, and a later lock
			// or tag call on the flagged one made the older version current.
			prefix := versionPrefix(meta.Bucket, meta.Key)
			c := b.Cursor()
			for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
				var other ObjectMeta
				if json.Unmarshal(v, &other) == nil && other.IsLatest && versionIsOlder(meta.VersionID, other.VersionID) {
					meta.IsLatest = false
					break
				}
			}
		}
		if meta.IsLatest && versionOrdering.Load() {
			if cur := getObjectMetaTx(tx.Bucket(objectsBucket), objectMetaKey(meta.Bucket, meta.Key)); cur != nil && versionIsOlder(meta.VersionID, cur.VersionID) {
				// The current version stays current. A writer may already
				// have marked its record noncurrent, expecting this one to
				// take over: mark it latest again.
				meta.IsLatest = false
				ck := versionKey(meta.Bucket, meta.Key, cur.VersionID)
				if data := b.Get(ck); data != nil {
					var cv ObjectMeta
					if json.Unmarshal(data, &cv) == nil && !cv.IsLatest {
						cv.IsLatest = true
						if d, err := json.Marshal(cv); err == nil {
							if err := b.Put(ck, d); err != nil {
								return err
							}
						}
					}
				}
			}
		}
		data, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		if meta.IsLatest {
			prefix := versionPrefix(meta.Bucket, meta.Key)
			type demotion struct {
				k []byte
				m ObjectMeta
			}
			var demote []demotion
			c := b.Cursor()
			for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
				var other ObjectMeta
				if err := json.Unmarshal(v, &other); err != nil || other.VersionID == meta.VersionID || !other.IsLatest {
					continue
				}
				other.IsLatest = false
				demote = append(demote, demotion{append([]byte{}, k...), other})
			}
			for _, d := range demote {
				dd, err := json.Marshal(d.m)
				if err != nil {
					return err
				}
				if err := b.Put(d.k, dd); err != nil {
					return err
				}
			}
		}
		vk := versionKey(meta.Bucket, meta.Key, meta.VersionID)
		os_, oc := versionStoredWeight(decodeMeta(b.Get(vk)))
		if err := b.Put(vk, data); err != nil {
			return err
		}
		ns, nc := versionStoredWeight(&meta)
		return adjustStoredTx(tx, meta.Bucket, ns-os_, nc-oc)
	})
}

func (s *Store) GetObjectVersion(bucket, key, versionID string) (*ObjectMeta, error) {
	var meta *ObjectMeta
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectVersionsBucket)
		if b == nil {
			return errRestoring
		}
		data := b.Get(versionKey(bucket, key, versionID))
		if data == nil {
			if restoring(tx) {
				return errRestoring
			}
			return notFound(fmt.Sprintf("version not found: %s/%s?versionId=%s", bucket, key, versionID))
		}
		meta = &ObjectMeta{}
		return json.Unmarshal(data, meta)
	})
	return meta, err
}

// LatestObjectVersion returns the newest surviving version of a key, or nil when
// the key has none.
//
// Version IDs are time-ordered and the index is sorted, so the newest version is
// the LAST entry under the key's prefix: the cursor seeks past the end and steps
// back once, rather than reading every version of the key. Callers that took the
// first entry of a listing were taking the OLDEST version, which is how deleting
// a delete marker used to resurrect a stale copy of the object.
func (s *Store) LatestObjectVersion(bucket, key string) (*ObjectMeta, error) {
	prefix := versionPrefix(bucket, key)
	var meta *ObjectMeta
	err := s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(objectVersionsBucket) == nil {
			return errRestoring
		}
		c := tx.Bucket(objectVersionsBucket).Cursor()
		// Seek past every version of this key, then step back to the last one.
		// Seek lands on the first key at or after the target; if the key sorts
		// beyond everything in the bucket, Last() is the candidate instead.
		k, v := c.Seek(append(append([]byte{}, prefix...), 0xff))
		if k == nil {
			k, v = c.Last()
		} else {
			k, v = c.Prev()
		}
		if k == nil || !bytes.HasPrefix(k, prefix) {
			return nil
		}
		var m ObjectMeta
		if err := json.Unmarshal(v, &m); err != nil {
			return err
		}
		meta = &m
		return nil
	})
	return meta, err
}

// DeleteObjectVersion removes a version. When the latest pointer names it, the
// newest surviving version becomes current in the same transaction, or the
// pointer goes when none survives.
//
// The S3 handler used to do the promotion itself, in three steps after the
// delete: read the newest survivor, mark it latest, repoint to it. When several
// versions of one key were deleted at once, another request could delete that
// survivor between the read and the write, and the write put it back. The key
// kept a version every client had deleted, and its bucket could never be
// deleted again. Doing it here makes it part of the applied command, so it also
// happens the same way on every node of a cluster.
func (s *Store) DeleteObjectVersion(bucket, key, versionID string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectVersionsBucket)
		vk := versionKey(bucket, key, versionID)
		vs, vc := versionStoredWeight(decodeMeta(b.Get(vk)))
		if err := b.Delete(vk); err != nil {
			return err
		}
		if err := adjustStoredTx(tx, bucket, -vs, -vc); err != nil {
			return err
		}
		ob := tx.Bucket(objectsBucket)
		mk := objectMetaKey(bucket, key)
		cur := getObjectMetaTx(ob, mk)
		if cur == nil || cur.VersionID != versionID {
			return nil
		}
		oSize, oCount := metaWeight(cur)
		prefix := versionPrefix(bucket, key)
		c := b.Cursor()
		k, v := c.Seek(append(append([]byte{}, prefix...), 0xff))
		if k == nil {
			k, v = c.Last()
		} else {
			k, v = c.Prev()
		}
		ps, pc := pointerStoredWeight(cur)
		if k == nil || !bytes.HasPrefix(k, prefix) {
			if err := ob.Delete(mk); err != nil {
				return err
			}
			if err := adjustStoredTx(tx, bucket, -ps, -pc); err != nil {
				return err
			}
			return adjustBucketStatsTx(tx, bucket, -oSize, -oCount)
		}
		var next ObjectMeta
		if err := json.Unmarshal(v, &next); err != nil {
			return err
		}
		next.IsLatest = true
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if err := b.Put(append([]byte{}, k...), data); err != nil {
			return err
		}
		if err := ob.Put(mk, data); err != nil {
			return err
		}
		ns, nc := pointerStoredWeight(&next)
		if err := adjustStoredTx(tx, bucket, ns-ps, nc-pc); err != nil {
			return err
		}
		nSize, nCount := metaWeight(&next)
		return adjustBucketStatsTx(tx, bucket, nSize-oSize, nCount-oCount)
	})
}

// versionListDecodeHook, when set by a test, is called for every version
// record ListObjectVersions decodes, so a test can count how many it read.
var versionListDecodeHook func()

// ListObjectVersions returns all versions for a bucket, optionally filtered by prefix.
func (s *Store) ListObjectVersions(bucket, prefix, keyMarker, versionMarker string, maxKeys int) ([]ObjectMeta, bool, error) {
	var versions []ObjectMeta
	bucketPrefix := []byte(bucket + "\x00")

	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectVersionsBucket)
		if b == nil || restoring(tx) {
			return errRestoring
		}
		c := b.Cursor()

		startKey := bucketPrefix
		if keyMarker != "" {
			if versionMarker != "" {
				startKey = versionKey(bucket, keyMarker, versionMarker)
			} else {
				// A key-marker on its own means "after this key", every version
				// of it included, as AWS defines it. Seeking to the key's prefix
				// returned all its versions again, so a client paging by key
				// marker saw them twice. Version ids never contain 0xff, so
				// this sorts after every version of the key and before the next.
				startKey = append(versionPrefix(bucket, keyMarker), 0xff)
			}
		}
		// Index keys are bucket\x00key\x00version, so every version of every
		// key under the prefix sits in one contiguous range that starts at
		// bucket\x00prefix. Seeking there and stopping at the end of the range
		// reads only the matching records. Starting at the bucket and skipping
		// non-matching keys decoded the bucket's whole version index on every
		// request, which cost seconds on large buckets.
		rangePrefix := bucketPrefix
		if prefix != "" {
			rangePrefix = []byte(bucket + "\x00" + prefix)
			if bytes.Compare(startKey, rangePrefix) < 0 {
				startKey = rangePrefix
			}
		}

		for k, v := c.Seek(startKey); k != nil; k, v = c.Next() {
			// Stop once we have left this bucket's entries, or the prefix range.
			if !bytes.HasPrefix(k, rangePrefix) {
				break
			}
			if versionListDecodeHook != nil {
				versionListDecodeHook()
			}

			var meta ObjectMeta
			if err := json.Unmarshal(v, &meta); err != nil {
				continue
			}

			// Skip the exact marker entry
			if keyMarker != "" && meta.Key == keyMarker && meta.VersionID == versionMarker {
				continue
			}

			// Apply prefix filter
			if prefix != "" && !strings.HasPrefix(meta.Key, prefix) {
				continue
			}

			versions = append(versions, meta)
			if maxKeys > 0 && len(versions) > maxKeys {
				return nil
			}
		}
		return nil
	})

	truncated := false
	if maxKeys > 0 && len(versions) > maxKeys {
		versions = versions[:maxKeys]
		truncated = true
	}

	return versions, truncated, err
}

// ListLatestObjects returns the latest version of each object in a bucket from
// the "latest pointer" metadata, filtered by prefix and startAfter and skipping
// delete markers. This is used by ListObjectsV2/V1 (and the dashboard) for
// versioned buckets, where the object data lives under .vs/ and is therefore
// invisible to the filesystem walk in the storage engine's ListObjects.
// ListLatestObjects returns the latest (non-delete-marker) objects in a bucket
// under prefix, after startAfter, up to maxKeys (maxKeys<=0 means all).
//
// It relies on BoltDB storing keys sorted: the cursor seeks straight to the
// continuation marker and reads only one page forward, then stops — O(log n +
// pageSize) per page and bounded memory, regardless of how many objects the
// bucket holds. (No read-everything-then-sort.)
func (s *Store) ListLatestObjects(bucket, prefix, startAfter string, maxKeys int) ([]ObjectMeta, bool, error) {
	bucketPrefix := bucket + "/"
	bp := []byte(bucketPrefix)

	// Jump straight to the page: start at the later of the prefix or the
	// continuation marker (both are valid lower bounds, keys are sorted).
	start := prefix
	if startAfter > start {
		start = startAfter
	}
	seekKey := []byte(bucketPrefix + start)

	var objects []ObjectMeta
	truncated := false

	err := s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(objectsBucket) == nil {
			return errRestoring
		}
		b := tx.Bucket(objectsBucket)
		c := b.Cursor()
		for k, v := c.Seek(seekKey); k != nil && bytes.HasPrefix(k, bp); k, v = c.Next() {
			var meta ObjectMeta
			if err := json.Unmarshal(v, &meta); err != nil {
				continue
			}
			// Guard against bucket-name aliasing in the shared key space.
			if meta.Bucket != bucket {
				continue
			}
			if prefix != "" && !strings.HasPrefix(meta.Key, prefix) {
				// Keys are sorted and we started at/after the prefix, so the first
				// key without the prefix ends the prefix range.
				break
			}
			if startAfter != "" && meta.Key <= startAfter {
				continue
			}
			// The latest version may be a delete marker — those are not listed.
			if meta.DeleteMarker {
				continue
			}
			if maxKeys > 0 && len(objects) >= maxKeys {
				truncated = true // a further matching key exists → there's another page
				break
			}
			objects = append(objects, meta)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return objects, truncated, nil
}

// CommonPrefixInfo is a listing "folder" (common prefix) plus a best-effort
// LastModified sourced from the first key under it (a directory-marker object at
// that prefix, or the folder's first child). Zero if unknown. S3 CommonPrefixes
// have no standard timestamp; this lets folders show a real date instead of a
// client-faked one (issue #35).
type CommonPrefixInfo struct {
	Prefix       string
	LastModified int64
}

// ListLatestObjectsDelimited lists the latest objects under prefix, collapsing
// keys that share a prefix up to the first delimiter into common prefixes
// ("folders"). It seeks PAST each folder's contents, so a folder level returns up
// to maxKeys folders+objects no matter how many objects each folder holds — fixing
// "folder-heavy buckets only show a few folders per page" and making the listing
// O(folders) instead of O(objects). Returns (direct objects, common prefixes,
// truncated, nextStartAfter).
func (s *Store) ListLatestObjectsDelimited(bucket, prefix, delimiter, startAfter string, maxKeys int) ([]ObjectMeta, []CommonPrefixInfo, bool, string, error) {
	if delimiter == "" {
		objs, trunc, err := s.ListLatestObjects(bucket, prefix, startAfter, maxKeys)
		next := ""
		if trunc && len(objs) > 0 {
			next = objs[len(objs)-1].Key
		}
		return objs, nil, trunc, next, err
	}

	bucketPrefix := bucket + "/"
	bp := []byte(bucketPrefix)
	start := prefix
	if startAfter > start {
		start = startAfter
	}
	seekKey := []byte(bucketPrefix + start)

	var objects []ObjectMeta
	var prefixes []CommonPrefixInfo
	truncated := false
	nextCursor := ""

	err := s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(objectsBucket) == nil {
			return errRestoring
		}
		b := tx.Bucket(objectsBucket)
		c := b.Cursor()
		k, v := c.Seek(seekKey)
		for k != nil && bytes.HasPrefix(k, bp) {
			var meta ObjectMeta
			if err := json.Unmarshal(v, &meta); err != nil {
				k, v = c.Next()
				continue
			}
			if meta.Bucket != bucket {
				k, v = c.Next()
				continue
			}
			key := meta.Key
			if prefix != "" && !strings.HasPrefix(key, prefix) {
				break // sorted keys: first key without the prefix ends the range
			}
			if startAfter != "" && key <= startAfter {
				k, v = c.Next()
				continue
			}

			rel := key[len(prefix):]
			if idx := strings.Index(rel, delimiter); idx >= 0 {
				cp := prefix + rel[:idx+len(delimiter)] // e.g. "photos/2026/"
				// A start-after that is this common prefix, or a key inside it,
				// means the prefix was already listed: V1 sends the last common
				// prefix of a page back as its marker, and S3 skips the whole
				// rolled-up prefix for it. Listing it again returned the same
				// prefix for every such marker, so a V1 client paging past a
				// folder never got further.
				if startAfter != "" && strings.HasPrefix(startAfter, cp) {
					k, v = c.Seek(append([]byte(bucketPrefix+cp), 0xff))
					continue
				}
				// A key whose latest version is a delete marker does not make
				// its folder exist: S3 lists a common prefix only when a live
				// object sits under it. Step to the next key, still inside the
				// folder; the first live one rolls the folder up and seeks past
				// the rest. Checking this before max-keys also keeps a trailing
				// folder of markers from marking a full page truncated.
				if meta.DeleteMarker {
					k, v = c.Next()
					continue
				}
				if maxKeys > 0 && len(objects)+len(prefixes) >= maxKeys {
					truncated = true
					break
				}
				// A "folder" (CommonPrefix) has no timestamp in S3, but the first key
				// under it does: either an explicit directory-marker object at that
				// prefix (key == cp) whose date the source preserved, or the folder's
				// first child. Carry that date on the CommonPrefix so folders don't
				// list dateless and clients (and the dashboard) don't fake a date
				// (issue #35). meta is this triggering key's metadata.
				prefixes = append(prefixes, CommonPrefixInfo{Prefix: cp, LastModified: meta.LastModified})
				nextCursor = cp + "\xff" // resume after every key under this folder
				k, v = c.Seek(append([]byte(bucketPrefix+cp), 0xff))
				continue
			}

			if meta.DeleteMarker { // a deleted object is not listed
				k, v = c.Next()
				continue
			}
			if maxKeys > 0 && len(objects)+len(prefixes) >= maxKeys {
				truncated = true
				break
			}
			objects = append(objects, meta)
			nextCursor = key
			k, v = c.Next()
		}
		return nil
	})
	if err != nil {
		return nil, nil, false, "", err
	}
	if !truncated {
		nextCursor = ""
	}
	return objects, prefixes, truncated, nextCursor, nil
}

// SetLatestVersion updates the objects bucket "latest pointer" for a key.
func (s *Store) SetLatestVersion(bucket, key, versionID string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		vb := tx.Bucket(objectVersionsBucket)
		data := vb.Get(versionKey(bucket, key, versionID))
		if data == nil {
			return fmt.Errorf("version not found")
		}
		ob := tx.Bucket(objectsBucket)
		mk := objectMetaKey(bucket, key)
		prior := getObjectMetaTx(ob, mk)
		oSize, oCount := metaWeight(prior)
		if err := ob.Put(mk, data); err != nil {
			return err
		}
		ps, pc := pointerStoredWeight(prior)
		ns, nc := pointerStoredWeight(decodeMeta(data))
		if err := adjustStoredTx(tx, bucket, ns-ps, nc-pc); err != nil {
			return err
		}
		// Repointing the latest pointer changes the bucket's live size/count (e.g.
		// promoting an older version or un-deleting on version delete), so adjust
		// the cached counters by the delta, like PutObjectMeta does.
		var nm ObjectMeta
		if json.Unmarshal(data, &nm) == nil {
			nSize, nCount := metaWeight(&nm)
			return adjustBucketStatsTx(tx, bucket, nSize-oSize, nCount-oCount)
		}
		return nil
	})
}

// UpdateObjectVersionMeta updates a version's metadata in-place (for lock operations).
func (s *Store) UpdateObjectVersionMeta(meta ObjectMeta) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectVersionsBucket)
		data, err := json.Marshal(meta)
		if err != nil {
			return err
		}
		vk := versionKey(meta.Bucket, meta.Key, meta.VersionID)
		vs, vc := versionStoredWeight(decodeMeta(b.Get(vk)))
		if err := b.Put(vk, data); err != nil {
			return err
		}
		nvs, nvc := versionStoredWeight(&meta)
		if err := adjustStoredTx(tx, meta.Bucket, nvs-vs, nvc-vc); err != nil {
			return err
		}
		// Also update the objects bucket if this is the latest, adjusting the cached
		// counters by the delta between the old and new latest pointer.
		if meta.IsLatest {
			ob := tx.Bucket(objectsBucket)
			mk := objectMetaKey(meta.Bucket, meta.Key)
			prior := getObjectMetaTx(ob, mk)
			oSize, oCount := metaWeight(prior)
			if err := ob.Put(mk, data); err != nil {
				return err
			}
			ps, pc := pointerStoredWeight(prior)
			ns, nc := pointerStoredWeight(&meta)
			if err := adjustStoredTx(tx, meta.Bucket, ns-ps, nc-pc); err != nil {
				return err
			}
			nSize, nCount := metaWeight(&meta)
			return adjustBucketStatsTx(tx, meta.Bucket, nSize-oSize, nCount-oCount)
		}
		return nil
	})
}

// Lifecycle rule operations

func (s *Store) PutLifecycleRule(bucket string, rule LifecycleRule) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(lifecycleBucket)
		data, err := json.Marshal(rule)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

func (s *Store) GetLifecycleRule(bucket string) (*LifecycleRule, error) {
	var rule *LifecycleRule
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(lifecycleBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return nil
		}
		rule = &LifecycleRule{}
		return json.Unmarshal(data, rule)
	})
	return rule, err
}

func (s *Store) DeleteLifecycleRule(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(lifecycleBucket)
		return b.Delete([]byte(bucket))
	})
}

func (s *Store) PutLifecycleConfig(bucket string, cfg LifecycleConfig) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(lifecycleBucket)
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

func (s *Store) GetLifecycleConfig(bucket string) (*LifecycleConfig, error) {
	var cfg *LifecycleConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(lifecycleBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return nil
		}
		// Try new multi-rule format first
		var mc LifecycleConfig
		if err := json.Unmarshal(data, &mc); err == nil && len(mc.Rules) > 0 {
			cfg = &mc
			return nil
		}
		// Fallback: old single-rule format
		var rule LifecycleRule
		if err := json.Unmarshal(data, &rule); err == nil && rule.Status != "" {
			cfg = &LifecycleConfig{Rules: []LifecycleRule{rule}}
			return nil
		}
		return nil
	})
	return cfg, err
}

// ScanObjects iterates all object metadata entries. Return false from fn to stop.
func (s *Store) ScanObjects(fn func(ObjectMeta) bool) error {
	return s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(objectsBucket) == nil {
			return errRestoring
		}
		b := tx.Bucket(objectsBucket)
		return b.ForEach(func(k, v []byte) error {
			var meta ObjectMeta
			if err := json.Unmarshal(v, &meta); err != nil {
				return nil // skip malformed entries
			}
			if !fn(meta) {
				return ErrStopIteration // break iteration
			}
			return nil
		})
	})
}

// ScanObjectVersions iterates all object version entries. Return false from fn to stop.
func (s *Store) ScanObjectVersions(fn func(ObjectMeta) bool) error {
	return s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(objectVersionsBucket)
		if b == nil || restoring(tx) {
			return errRestoring
		}
		return b.ForEach(func(k, v []byte) error {
			var meta ObjectMeta
			if err := json.Unmarshal(v, &meta); err != nil {
				return nil
			}
			if !fn(meta) {
				return ErrStopIteration
			}
			return nil
		})
	})
}

// Website config operations

func (s *Store) PutWebsiteConfig(bucket string, cfg WebsiteConfig) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(websitesBucket)
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

func (s *Store) GetWebsiteConfig(bucket string) (*WebsiteConfig, error) {
	var cfg *WebsiteConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(websitesBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("no website config for bucket: %s", bucket)
		}
		cfg = &WebsiteConfig{}
		return json.Unmarshal(data, cfg)
	})
	return cfg, err
}

func (s *Store) DeleteWebsiteConfig(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(websitesBucket)
		return b.Delete([]byte(bucket))
	})
}

func (s *Store) IsBucketWebsite(bucket string) bool {
	_, err := s.GetWebsiteConfig(bucket)
	return err == nil
}

// IAM User operations

func (s *Store) CreateIAMUser(user IAMUser) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamUsersBucket)
		if b.Get([]byte(user.Name)) != nil {
			return fmt.Errorf("user already exists: %s", user.Name)
		}
		data, err := json.Marshal(user)
		if err != nil {
			return err
		}
		return b.Put([]byte(user.Name), data)
	})
}

func (s *Store) GetIAMUser(name string) (*IAMUser, error) {
	var user *IAMUser
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamUsersBucket)
		data := b.Get([]byte(name))
		if data == nil {
			return fmt.Errorf("user not found: %s", name)
		}
		user = &IAMUser{}
		return json.Unmarshal(data, user)
	})
	return user, err
}

func (s *Store) ListIAMUsers() ([]IAMUser, error) {
	var users []IAMUser
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamUsersBucket)
		return b.ForEach(func(k, v []byte) error {
			var user IAMUser
			if err := json.Unmarshal(v, &user); err != nil {
				return err
			}
			users = append(users, user)
			return nil
		})
	})
	return users, err
}

func (s *Store) UpdateIAMUser(user IAMUser) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamUsersBucket)
		if b.Get([]byte(user.Name)) == nil {
			return fmt.Errorf("user not found: %s", user.Name)
		}
		data, err := json.Marshal(user)
		if err != nil {
			return err
		}
		return b.Put([]byte(user.Name), data)
	})
}

func (s *Store) DeleteIAMUser(name string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamUsersBucket)
		return b.Delete([]byte(name))
	})
}

// IAM Group operations

func (s *Store) CreateIAMGroup(group IAMGroup) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamGroupsBucket)
		if b.Get([]byte(group.Name)) != nil {
			return fmt.Errorf("group already exists: %s", group.Name)
		}
		data, err := json.Marshal(group)
		if err != nil {
			return err
		}
		return b.Put([]byte(group.Name), data)
	})
}

func (s *Store) GetIAMGroup(name string) (*IAMGroup, error) {
	var group *IAMGroup
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamGroupsBucket)
		data := b.Get([]byte(name))
		if data == nil {
			return fmt.Errorf("group not found: %s", name)
		}
		group = &IAMGroup{}
		return json.Unmarshal(data, group)
	})
	return group, err
}

func (s *Store) ListIAMGroups() ([]IAMGroup, error) {
	var groups []IAMGroup
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamGroupsBucket)
		return b.ForEach(func(k, v []byte) error {
			var group IAMGroup
			if err := json.Unmarshal(v, &group); err != nil {
				return err
			}
			groups = append(groups, group)
			return nil
		})
	})
	return groups, err
}

func (s *Store) UpdateIAMGroup(group IAMGroup) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamGroupsBucket)
		if b.Get([]byte(group.Name)) == nil {
			return fmt.Errorf("group not found: %s", group.Name)
		}
		data, err := json.Marshal(group)
		if err != nil {
			return err
		}
		return b.Put([]byte(group.Name), data)
	})
}

func (s *Store) DeleteIAMGroup(name string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamGroupsBucket)
		return b.Delete([]byte(name))
	})
}

// IAM Policy operations

func (s *Store) CreateIAMPolicy(policy IAMPolicy) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamPoliciesBucket)
		if b.Get([]byte(policy.Name)) != nil {
			return fmt.Errorf("policy already exists: %s", policy.Name)
		}
		data, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		return b.Put([]byte(policy.Name), data)
	})
}

func (s *Store) GetIAMPolicy(name string) (*IAMPolicy, error) {
	var policy *IAMPolicy
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamPoliciesBucket)
		data := b.Get([]byte(name))
		if data == nil {
			return fmt.Errorf("policy not found: %s", name)
		}
		policy = &IAMPolicy{}
		return json.Unmarshal(data, policy)
	})
	return policy, err
}

func (s *Store) ListIAMPolicies() ([]IAMPolicy, error) {
	var policies []IAMPolicy
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamPoliciesBucket)
		return b.ForEach(func(k, v []byte) error {
			var policy IAMPolicy
			if err := json.Unmarshal(v, &policy); err != nil {
				return err
			}
			policies = append(policies, policy)
			return nil
		})
	})
	return policies, err
}

func (s *Store) UpdateIAMPolicy(policy IAMPolicy) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamPoliciesBucket)
		data, err := json.Marshal(policy)
		if err != nil {
			return err
		}
		return b.Put([]byte(policy.Name), data)
	})
}

func (s *Store) DeleteIAMPolicy(name string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(iamPoliciesBucket)
		return b.Delete([]byte(name))
	})
}

// GetUserPolicies resolves all policies for a user (direct + via groups).
func (s *Store) GetUserPolicies(userName string) ([]IAMPolicy, error) {
	user, err := s.GetIAMUser(userName)
	if err != nil {
		return nil, err
	}

	policyNames := make(map[string]bool)
	for _, arn := range user.PolicyARNs {
		policyNames[arn] = true
	}

	// A group or policy that no longer exists grants nothing and is skipped.
	// One that exists but cannot be read is an error: skipping it used to drop
	// whatever it said, a Deny included, and the identity went on with the rest.
	for _, groupName := range user.Groups {
		group, err := s.GetIAMGroup(groupName)
		if err != nil {
			if strings.Contains(err.Error(), "not found") {
				continue
			}
			return nil, fmt.Errorf("read group %s: %w", groupName, err)
		}
		for _, arn := range group.PolicyARNs {
			policyNames[arn] = true
		}
	}

	var policies []IAMPolicy
	for name := range policyNames {
		policy, err := s.GetIAMPolicy(name)
		if err != nil {
			if strings.Contains(err.Error(), "not found") {
				continue
			}
			return nil, fmt.Errorf("read policy %s: %w", name, err)
		}
		policies = append(policies, *policy)
	}
	return policies, nil
}

// CORS config operations

func (s *Store) PutCORSConfig(bucket string, cfg CORSConfig) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(corsBucket)
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

// GetCORSConfig returns the bucket's CORS configuration, or (nil, nil) when the
// bucket has none. A nil config is not an error, so every caller has to check it
// separately: three of them once ranged straight over cfg.Rules and panicked on
// buckets that had never been given a CORS policy.
func (s *Store) GetCORSConfig(bucket string) (*CORSConfig, error) {
	var cfg *CORSConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(corsBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return nil
		}
		cfg = &CORSConfig{}
		return json.Unmarshal(data, cfg)
	})
	return cfg, err
}

func (s *Store) DeleteCORSConfig(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(corsBucket)
		return b.Delete([]byte(bucket))
	})
}

// Audit trail operations

func auditKey(nanos int64) []byte {
	key := make([]byte, 8)
	binary.BigEndian.PutUint64(key, uint64(nanos))
	return key
}

func (s *Store) PutAuditEntry(entry AuditEntry) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(auditBucket)
		data, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		return b.Put(auditKey(entry.Time), data)
	})
}

func (s *Store) ListAuditEntries(limit int, fromUnixNano, toUnixNano int64, user, bucket string) ([]AuditEntry, error) {
	var entries []AuditEntry
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(auditBucket)
		c := b.Cursor()

		// Iterate in reverse (newest first)
		var k, v []byte
		if toUnixNano > 0 {
			k, v = c.Seek(auditKey(toUnixNano))
			if k == nil {
				k, v = c.Last()
			} else {
				k, v = c.Prev()
			}
		} else {
			k, v = c.Last()
		}

		for ; k != nil; k, v = c.Prev() {
			if fromUnixNano > 0 {
				ts := int64(binary.BigEndian.Uint64(k))
				if ts < fromUnixNano {
					break
				}
			}

			var entry AuditEntry
			if err := json.Unmarshal(v, &entry); err != nil {
				continue
			}

			// Apply filters
			if user != "" && entry.UserID != user && entry.Principal != user {
				continue
			}
			if bucket != "" && !strings.Contains(entry.Resource, bucket) {
				continue
			}

			entries = append(entries, entry)
			if limit > 0 && len(entries) >= limit {
				break
			}
		}
		return nil
	})
	return entries, err
}

func (s *Store) PruneAuditEntries(olderThan time.Time) (int, error) {
	cutoff := olderThan.UnixNano()
	pruned := 0
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(auditBucket)
		c := b.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			ts := int64(binary.BigEndian.Uint64(k))
			if ts >= cutoff {
				break
			}
			if err := b.Delete(k); err != nil {
				return err
			}
			pruned++
		}
		return nil
	})
	return pruned, err
}

// Notification config operations

func (s *Store) PutNotificationConfig(bucket string, cfg BucketNotificationConfig) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(notificationBucket)
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

func (s *Store) GetNotificationConfig(bucket string) (*BucketNotificationConfig, error) {
	var cfg *BucketNotificationConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(notificationBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("no notification config for bucket: %s", bucket)
		}
		cfg = &BucketNotificationConfig{}
		return json.Unmarshal(data, cfg)
	})
	return cfg, err
}

func (s *Store) DeleteNotificationConfig(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(notificationBucket)
		return b.Delete([]byte(bucket))
	})
}

func (s *Store) ListNotificationConfigs() (map[string]BucketNotificationConfig, error) {
	configs := make(map[string]BucketNotificationConfig)
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(notificationBucket)
		return b.ForEach(func(k, v []byte) error {
			var cfg BucketNotificationConfig
			if err := json.Unmarshal(v, &cfg); err != nil {
				return nil
			}
			configs[string(k)] = cfg
			return nil
		})
	})
	return configs, err
}

// Replication queue operations

func replicationKey(id uint64) []byte {
	key := make([]byte, 8)
	binary.BigEndian.PutUint64(key, id)
	return key
}

func (s *Store) EnqueueReplication(event ReplicationEvent) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationQueueBucket)
		id, _ := b.NextSequence()
		event.ID = id
		if event.CreatedAt == 0 {
			event.CreatedAt = time.Now().Unix()
		}
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		return b.Put(replicationKey(id), data)
	})
}

func (s *Store) DequeueReplication(limit int, now int64) ([]ReplicationEvent, error) {
	var events []ReplicationEvent
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationQueueBucket)
		c := b.Cursor()
		for k, v := c.First(); k != nil && len(events) < limit; k, v = c.Next() {
			var event ReplicationEvent
			if err := json.Unmarshal(v, &event); err != nil {
				continue
			}
			if event.NextRetryAt > now {
				continue
			}
			events = append(events, event)
		}
		return nil
	})
	return events, err
}

func (s *Store) AckReplication(id uint64) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationQueueBucket)
		return b.Delete(replicationKey(id))
	})
}

func (s *Store) NackReplication(id uint64, retryCount int, nextRetryAt int64) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationQueueBucket)
		data := b.Get(replicationKey(id))
		if data == nil {
			return nil
		}
		var event ReplicationEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return err
		}
		event.RetryCount = retryCount
		event.NextRetryAt = nextRetryAt
		updated, err := json.Marshal(event)
		if err != nil {
			return err
		}
		return b.Put(replicationKey(id), updated)
	})
}

func (s *Store) DeadLetterReplication(id uint64) error {
	return s.AckReplication(id) // remove from queue
}

func (s *Store) ReplicationQueueDepth() (int, error) {
	count := 0
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationQueueBucket)
		count = b.Stats().KeyN
		return nil
	})
	return count, err
}

func (s *Store) ListReplicationQueue(limit int) ([]ReplicationEvent, error) {
	var events []ReplicationEvent
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationQueueBucket)
		c := b.Cursor()
		for k, v := c.First(); k != nil && len(events) < limit; k, v = c.Next() {
			var event ReplicationEvent
			if err := json.Unmarshal(v, &event); err != nil {
				continue
			}
			events = append(events, event)
		}
		return nil
	})
	return events, err
}

func (s *Store) PutReplicationStatus(status ReplicationStatus) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationStatusBucket)
		data, err := json.Marshal(status)
		if err != nil {
			return err
		}
		return b.Put([]byte(status.Peer), data)
	})
}

func (s *Store) GetReplicationStatuses() ([]ReplicationStatus, error) {
	var statuses []ReplicationStatus
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationStatusBucket)
		return b.ForEach(func(k, v []byte) error {
			var status ReplicationStatus
			if err := json.Unmarshal(v, &status); err != nil {
				return nil
			}
			statuses = append(statuses, status)
			return nil
		})
	})
	return statuses, err
}

// Backup record operations

func (s *Store) PutBackupRecord(record BackupRecord) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(backupHistoryBucket)
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		return b.Put([]byte(record.ID), data)
	})
}

// BackupDB writes a consistent copy of the whole metadata database to w, in
// bbolt's own file format, so the copy can be put in place of metadata.db to
// restore. It runs inside one read transaction (Tx.WriteTo), which sees a
// single point in time while writers carry on. A long copy does delay a writer
// that needs to grow the database file, so callers should write to fast local
// storage.
func (s *Store) BackupDB(w io.Writer) (int64, error) {
	var n int64
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		n, err = tx.WriteTo(w)
		return err
	})
	return n, err
}

func (s *Store) ListBackupRecords(limit int) ([]BackupRecord, error) {
	var records []BackupRecord
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(backupHistoryBucket)
		c := b.Cursor()
		for k, v := c.Last(); k != nil; k, v = c.Prev() {
			var record BackupRecord
			if err := json.Unmarshal(v, &record); err != nil {
				continue
			}
			records = append(records, record)
			if limit > 0 && len(records) >= limit {
				break
			}
		}
		return nil
	})
	return records, err
}

// Version tag operations

func (s *Store) PutVersionTag(key string, data []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(versionTagsBucket)
		return b.Put([]byte(key), data)
	})
}

func (s *Store) GetVersionTag(key string) ([]byte, error) {
	var data []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(versionTagsBucket)
		v := b.Get([]byte(key))
		if v == nil {
			return fmt.Errorf("version tag not found")
		}
		data = make([]byte, len(v))
		copy(data, v)
		return nil
	})
	return data, err
}

func (s *Store) DeleteVersionTag(key string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(versionTagsBucket)
		return b.Delete([]byte(key))
	})
}

func (s *Store) ListVersionTags(prefix string) ([][]byte, error) {
	var entries [][]byte
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(versionTagsBucket)
		c := b.Cursor()
		pfx := []byte(prefix)
		for k, v := c.Seek(pfx); k != nil && len(k) >= len(pfx) && string(k[:len(pfx)]) == string(pfx); k, v = c.Next() {
			data := make([]byte, len(v))
			copy(data, v)
			entries = append(entries, data)
		}
		return nil
	})
	return entries, err
}

// DeleteExpiredAccessKeys removes STS keys that have expired.
func (s *Store) DeleteExpiredAccessKeys() (int, error) {
	return s.DeleteExpiredAccessKeysAt(time.Now().Unix())
}

// Lambda trigger operations

func (s *Store) PutLambdaConfig(bucket string, cfg BucketLambdaConfig) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(lambdaTriggersBucket)
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

func (s *Store) GetLambdaConfig(bucket string) (*BucketLambdaConfig, error) {
	var cfg *BucketLambdaConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(lambdaTriggersBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("no lambda config for bucket: %s", bucket)
		}
		cfg = &BucketLambdaConfig{}
		return json.Unmarshal(data, cfg)
	})
	return cfg, err
}

func (s *Store) DeleteLambdaConfig(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(lambdaTriggersBucket)
		return b.Delete([]byte(bucket))
	})
}

func (s *Store) ListLambdaConfigs() (map[string]BucketLambdaConfig, error) {
	configs := make(map[string]BucketLambdaConfig)
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(lambdaTriggersBucket)
		return b.ForEach(func(k, v []byte) error {
			var cfg BucketLambdaConfig
			if err := json.Unmarshal(v, &cfg); err != nil {
				return nil
			}
			configs[string(k)] = cfg
			return nil
		})
	})
	return configs, err
}

// Bucket encryption config operations

func (s *Store) PutEncryptionConfig(bucket string, cfg BucketEncryptionConfig) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(encryptionConfigBucket)
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

func (s *Store) GetEncryptionConfig(bucket string) (*BucketEncryptionConfig, error) {
	var cfg *BucketEncryptionConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(encryptionConfigBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("no encryption config for bucket: %s", bucket)
		}
		cfg = &BucketEncryptionConfig{}
		return json.Unmarshal(data, cfg)
	})
	return cfg, err
}

func (s *Store) DeleteEncryptionConfig(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(encryptionConfigBucket)
		return b.Delete([]byte(bucket))
	})
}

// Public access block operations

func (s *Store) PutPublicAccessBlock(bucket string, cfg PublicAccessBlockConfig) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(publicAccessBlockBucket)
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

func (s *Store) GetPublicAccessBlock(bucket string) (*PublicAccessBlockConfig, error) {
	var cfg *PublicAccessBlockConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(publicAccessBlockBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("no public access block for bucket: %s", bucket)
		}
		cfg = &PublicAccessBlockConfig{}
		return json.Unmarshal(data, cfg)
	})
	return cfg, err
}

func (s *Store) DeletePublicAccessBlock(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(publicAccessBlockBucket)
		return b.Delete([]byte(bucket))
	})
}

// Bucket logging config operations

func (s *Store) PutLoggingConfig(bucket string, cfg BucketLoggingConfig) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(loggingConfigBucket)
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		return b.Put([]byte(bucket), data)
	})
}

func (s *Store) GetLoggingConfig(bucket string) (*BucketLoggingConfig, error) {
	var cfg *BucketLoggingConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(loggingConfigBucket)
		data := b.Get([]byte(bucket))
		if data == nil {
			return fmt.Errorf("no logging config for bucket: %s", bucket)
		}
		cfg = &BucketLoggingConfig{}
		return json.Unmarshal(data, cfg)
	})
	return cfg, err
}

func (s *Store) DeleteLoggingConfig(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(loggingConfigBucket)
		return b.Delete([]byte(bucket))
	})
}

// ChangeLogRawEntry is a raw key-value pair from the change log bucket.
type ChangeLogRawEntry struct {
	Key   []byte
	Value []byte
}

// AppendChangeLog appends a new entry to the change log with an auto-incrementing sequence key.
func (s *Store) AppendChangeLog(data []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(changeLogBucket)
		seq, err := b.NextSequence()
		if err != nil {
			return err
		}
		key := make([]byte, 8)
		binary.BigEndian.PutUint64(key, seq)
		return b.Put(key, data)
	})
}

// ReadChangeLog returns entries with sequence numbers greater than sinceSeq, up to limit.
func (s *Store) ReadChangeLog(sinceSeq uint64, limit int) ([]ChangeLogRawEntry, error) {
	var entries []ChangeLogRawEntry
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(changeLogBucket)
		c := b.Cursor()

		startKey := make([]byte, 8)
		binary.BigEndian.PutUint64(startKey, sinceSeq+1)

		count := 0
		for k, v := c.Seek(startKey); k != nil && count < limit; k, v = c.Next() {
			kCopy := make([]byte, len(k))
			copy(kCopy, k)
			vCopy := make([]byte, len(v))
			copy(vCopy, v)
			entries = append(entries, ChangeLogRawEntry{Key: kCopy, Value: vCopy})
			count++
		}
		return nil
	})
	return entries, err
}

// TrimChangeLog removes all entries with sequence numbers less than beforeSeq.
func (s *Store) TrimChangeLog(beforeSeq uint64) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(changeLogBucket)
		c := b.Cursor()

		maxKey := make([]byte, 8)
		binary.BigEndian.PutUint64(maxKey, beforeSeq)

		var keysToDelete [][]byte
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			if binary.BigEndian.Uint64(k) < beforeSeq {
				kCopy := make([]byte, len(k))
				copy(kCopy, k)
				keysToDelete = append(keysToDelete, kCopy)
			} else {
				break
			}
		}

		for _, k := range keysToDelete {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

// ChangeLogSeq returns the current highest sequence number in the change log.
func (s *Store) ChangeLogSeq() (uint64, error) {
	var seq uint64
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(changeLogBucket)
		seq = b.Sequence()
		return nil
	})
	return seq, err
}

// PutReplicationConfig stores a bucket's replication configuration as a JSON string.
func (s *Store) PutReplicationConfig(bucket, data string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationConfigBucket)
		return b.Put([]byte(bucket), []byte(data))
	})
}

// GetReplicationConfig returns the replication configuration JSON for a bucket.
func (s *Store) GetReplicationConfig(bucket string) (string, error) {
	var data string
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationConfigBucket)
		v := b.Get([]byte(bucket))
		if v != nil {
			data = string(v)
		}
		return nil
	})
	return data, err
}

// DeleteReplicationConfig removes the replication configuration for a bucket.
func (s *Store) DeleteReplicationConfig(bucket string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(replicationConfigBucket)
		return b.Delete([]byte(bucket))
	})
}

// shardMapKey is where the committed metadata-shard assignment lives. It is
// cluster-wide singleton state, held as raw bytes so this package stays free of
// any dependency on the cluster package (issue #50).
var shardMapKey = []byte("shard_map")

// PutShardMap persists the committed shard assignment. The bytes are opaque
// here: the cluster package owns the format and validates a change before it
// reaches the store.
func (s *Store) PutShardMap(encoded []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(serverSettingsBucket).Put(shardMapKey, encoded)
	})
}

// GetShardMap returns the committed shard assignment, or nil when the cluster
// has never committed one. A nil result means "not sharded yet", never "the
// assignment is empty".
func (s *Store) GetShardMap() ([]byte, error) {
	var out []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		if v := tx.Bucket(serverSettingsBucket).Get(shardMapKey); v != nil {
			out = append([]byte(nil), v...)
		}
		return nil
	})
	return out, err
}

// SetAdminCredentials persists admin credentials to the metadata store.
func (s *Store) SetAdminCredentials(accessKey, secretKey string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(serverSettingsBucket)
		if err := b.Put([]byte("admin_access_key"), []byte(accessKey)); err != nil {
			return err
		}
		return b.Put([]byte("admin_secret_key"), []byte(secretKey))
	})
}

// GetAdminCredentials retrieves persisted admin credentials.
// Returns empty strings if no credentials have been persisted.
func (s *Store) GetAdminCredentials() (accessKey, secretKey string, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(serverSettingsBucket)
		if ak := b.Get([]byte("admin_access_key")); ak != nil {
			accessKey = string(ak)
		}
		if sk := b.Get([]byte("admin_secret_key")); sk != nil {
			secretKey = string(sk)
		}
		return nil
	})
	return
}

// jwtSigningKeyKey holds the console's JWT signing key. It is per installation
// and random, never derived from a credential: deriving it from the admin secret
// meant anyone who learned that secret could mint admin sessions offline,
// forever, without ever logging in.
var jwtSigningKeyKey = []byte("jwt_signing_key")

// GetJWTSigningKey returns the persisted console signing key, or nil when this
// installation has never had one.
func (s *Store) GetJWTSigningKey() ([]byte, error) {
	var out []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		if v := tx.Bucket(serverSettingsBucket).Get(jwtSigningKeyKey); v != nil {
			out = append([]byte(nil), v...)
		}
		return nil
	})
	return out, err
}

// SetJWTSigningKey persists the console signing key. Replacing it invalidates
// every session signed with the previous one, which is what a credential change
// should do.
func (s *Store) SetJWTSigningKey(key []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(serverSettingsBucket).Put(jwtSigningKeyKey, key)
	})
}

// conditionValues is a condition's value list. AWS accepts a single string as
// well as an array ("aws:SourceIp": "203.0.113.0/24"), and both must parse:
// failing here would drop the whole policy and with it every Deny.
// conditionValues is one condition key's values: a string, a bare boolean or
// number ("aws:SecureTransport": false, as Terraform's jsonencode writes it),
// or an array of them, read as IAM policies read them. Only strings were
// accepted, and a policy with a boolean failed to parse as a whole, so none of
// its Denies applied.
type conditionValues []string

func (c *conditionValues) UnmarshalJSON(b []byte) error {
	v, err := iam.ConditionValuesFromJSON(b)
	if err != nil {
		return err
	}
	*c = v
	return nil
}

// bucketPolicyDoc is a bucket policy as stored.
type bucketPolicyDoc struct {
	Statement policyStatements `json:"Statement"`
}

type policyStatement struct {
	Effect       string                                `json:"Effect"`
	Principal    interface{}                           `json:"Principal"`
	NotPrincipal interface{}                           `json:"NotPrincipal"`
	Action       interface{}                           `json:"Action"`
	NotAction    interface{}                           `json:"NotAction"`
	Resource     interface{}                           `json:"Resource"`
	NotResource  interface{}                           `json:"NotResource"`
	Condition    map[string]map[string]conditionValues `json:"Condition"`
}

// policyStatements accepts a single statement object as well as an array,
// as AWS does.
type policyStatements []policyStatement

func (s *policyStatements) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '{' {
		var one policyStatement
		if err := json.Unmarshal(b, &one); err != nil {
			return err
		}
		*s = policyStatements{one}
		return nil
	}
	var many []policyStatement
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*s = many
	return nil
}

// ValidateBucketPolicy reports a policy this server could not read. It was
// stored if it was JSON at all, and then none of its Denies applied.
func ValidateBucketPolicy(policyJSON []byte) error {
	var policy bucketPolicyDoc
	return json.Unmarshal(policyJSON, &policy)
}

// BucketPolicyIsPublic reports whether a policy would grant something to
// everyone, which BlockPublicPolicy refuses to store (AWS answers 403).
//
// "Everyone" is what the anonymous read path grants to: an Allow whose
// Principal is the wildcard, or whose NotPrincipal does not name it
// (allowStatementCoversAnonymous). As on AWS, a statement held to fixed
// callers by a condition is not public: a condition on the source address,
// network, account, organization or principal, with values that are not
// wildcards, and an operator that is neither IfExists (which lets a request
// without the key through) nor a negation. Any other condition,
// aws:SecureTransport for one, still leaves the statement open to the
// internet. An unreadable policy is reported as not public;
// ValidateBucketPolicy refuses it first.
func BucketPolicyIsPublic(policyJSON []byte) bool {
	var policy bucketPolicyDoc
	if err := json.Unmarshal(policyJSON, &policy); err != nil {
		return false
	}
	for _, stmt := range policy.Statement {
		if !strings.EqualFold(stmt.Effect, "Allow") {
			continue
		}
		if stmt.Principal == nil && stmt.NotPrincipal == nil {
			continue
		}
		if stmt.Principal != nil && !isAnonymousPrincipal(stmt.Principal) {
			continue
		}
		if stmt.NotPrincipal != nil && isAnonymousPrincipal(stmt.NotPrincipal) {
			continue
		}
		if conditionRestrictsCallers(stmt.Condition) {
			continue
		}
		return true
	}
	return false
}

// restrictingConditionKeys are the condition keys that hold a statement to
// known callers, the ones AWS reads when it decides that a policy is not
// public.
var restrictingConditionKeys = map[string]bool{
	"aws:sourceip":              true,
	"aws:sourcevpc":             true,
	"aws:sourcevpce":            true,
	"aws:sourcearn":             true,
	"aws:sourceaccount":         true,
	"aws:sourceowner":           true,
	"aws:principalorgid":        true,
	"aws:principalaccount":      true,
	"aws:principalarn":          true,
	"aws:userid":                true,
	"aws:username":              true,
	"s3:dataaccesspointarn":     true,
	"s3:dataaccesspointaccount": true,
}

// conditionRestrictsCallers reports whether a statement's Condition holds it
// to fixed callers (see BucketPolicyIsPublic).
func conditionRestrictsCallers(cond map[string]map[string]conditionValues) bool {
	for op, kvs := range cond {
		// IfExists lets a request without the key through, a negated
		// operator (NotIpAddress, StringNotEquals) lets everyone else
		// through, and Null only asks whether the key is present: none of
		// them holds the statement to known callers.
		lop := strings.ToLower(op)
		if strings.HasSuffix(lop, "ifexists") || strings.Contains(lop, "not") || lop == "null" {
			continue
		}
		for k, vals := range kvs {
			if !restrictingConditionKeys[strings.ToLower(k)] || len(vals) == 0 {
				continue
			}
			open := false
			for _, v := range vals {
				if strings.Contains(v, "*") || v == "0.0.0.0/0" || v == "::/0" {
					open = true
					break
				}
			}
			if !open {
				return true
			}
		}
	}
	return false
}

var unreadablePolicyWarned sync.Map

func warnUnreadablePolicy(bucket string, err error) {
	if _, seen := unreadablePolicyWarned.LoadOrStore(bucket, true); !seen {
		slog.Warn("this bucket's policy cannot be read, so its Deny statements do not apply; store it again", "bucket", bucket, "error", err)
	}
}

// versionOrdering switches on the rule that the highest version ID is
// current (versionIsOlder). It is for active-active replication, where every
// site must reach the same current version whatever order versions arrive
// in. Without it, the last version committed is current, as before 5.0.12:
// on a Raft cluster a node whose applied state lags the leader takes the ID
// of a new write from its own clock and its stale view of the key, so under
// clock skew a later write could take a lower ID, and the rule would keep
// the earlier write current after the later one had been acknowledged.
var versionOrdering atomic.Bool

// SetVersionOrdering turns the highest-ID-is-current rule on (active-active
// replication) or off. Set once at startup, the same on every node.
func SetVersionOrdering(on bool) { versionOrdering.Store(on) }

// versionIsOlder reports whether version id was created before cur, both
// being IDs that start with their creation time (see NewVersionID).
//
// The highest such ID is a key's current version. That is enforced here,
// where the version is committed, and not only where the ID is chosen: an
// upload takes its ID before its body arrives, so a slow upload that began
// first finished last and became current with the lower ID, while another
// site that applied both made the higher one current, and the sites
// disagreed. A version that loses is kept, as a noncurrent version, as S3
// keeps the earlier of two concurrent writes. The null version and an
// object from before versioning carry no time, and are not compared.
func versionIsOlder(id, cur string) bool {
	if id == cur || !versionOrdering.Load() {
		return false
	}
	a, okA := VersionIDTime(id)
	b, okB := VersionIDTime(cur)
	return okA && okB && (a < b || (a == b && id < cur))
}

func (m *ObjectMeta) versionIDOr(def string) string {
	if m == nil {
		return def
	}
	return m.VersionID
}

// The stored usage of a bucket is the size and count of everything it keeps:
// every version (delete markers hold nothing) and every object written
// without versioning. A bucket quota on a cluster is held to it.
//
// A quota on one server is held to the bytes on its disk (BucketSize). On a
// cluster each node only sees its own disk, so each node held the quota on
// its own share and the bucket could grow to several times its quota. This
// figure is kept in the metadata, adjusted in the same transaction as each
// write the Raft state machine applies, so every node holds the same value.
// It counts an object's size once, as the client wrote it, however many
// nodes hold a copy and whatever compression does on disk.

// versionStoredWeight is a version record's share of the stored usage.
func versionStoredWeight(m *ObjectMeta) (int64, int64) {
	if m == nil || m.DeleteMarker {
		return 0, 0
	}
	return m.Size, 1
}

// pointerStoredWeight is a key's current record's share. A record that names
// a version is counted with the versions; only an object written without
// versioning, which has no version record, counts here.
func pointerStoredWeight(m *ObjectMeta) (int64, int64) {
	if m == nil || m.DeleteMarker || m.VersionID != "" {
		return 0, 0
	}
	return m.Size, 1
}

func decodeMeta(data []byte) *ObjectMeta {
	if data == nil {
		return nil
	}
	var m ObjectMeta
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return &m
}

// adjustStoredTx moves a bucket's stored usage by a write already made in
// tx. A bucket with no figure yet (created before 5.0.13, or emptied) is
// measured instead, in the same transaction, after the write, so the figure
// includes it. Every node measures at the same point of the Raft log, so all
// reach the same value.
func adjustStoredTx(tx *bolt.Tx, bucket string, dSize, dCount int64) error {
	if dSize == 0 && dCount == 0 {
		return nil
	}
	sb := tx.Bucket(bucketStoredBucket)
	if sb == nil {
		return nil
	}
	var st BucketStat
	if data := sb.Get([]byte(bucket)); data != nil {
		if err := json.Unmarshal(data, &st); err != nil {
			return err
		}
		st.Size, st.Count = max(0, st.Size+dSize), max(0, st.Count+dCount)
	} else {
		st = measureStoredTx(tx, bucket)
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return sb.Put([]byte(bucket), data)
}

// measureStoredTx adds up a bucket's stored usage from its records.
func measureStoredTx(tx *bolt.Tx, bucket string) BucketStat {
	var st BucketStat
	add := func(s, c int64) { st.Size += s; st.Count += c }
	if ob := tx.Bucket(objectsBucket); ob != nil {
		prefix := []byte(bucket + "/")
		c := ob.Cursor()
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			add(pointerStoredWeight(decodeMeta(v)))
		}
	}
	if vb := tx.Bucket(objectVersionsBucket); vb != nil {
		prefix := []byte(bucket + "\x00")
		c := vb.Cursor()
		for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
			add(versionStoredWeight(decodeMeta(v)))
		}
	}
	return st
}

// BucketStoredUsage is the size and count of everything the bucket keeps,
// every version included, as the metadata records it: the same on every node
// of a cluster.
//
// A bucket with no figure is measured and the figure kept, so it is measured
// once: measured on every call, a bucket over its quota (whose writes all
// fail, so none sets the figure) was walked on every refused request.
func (s *Store) BucketStoredUsage(bucket string) (BucketStat, error) {
	var st BucketStat
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		if sb := tx.Bucket(bucketStoredBucket); sb != nil {
			if data := sb.Get([]byte(bucket)); data != nil {
				found = true
				return json.Unmarshal(data, &st)
			}
		}
		return nil
	})
	if err != nil || found {
		return st, err
	}
	// The figure always equals the records at any transaction, so a figure
	// measured here is the one every other node holds or measures.
	err = s.db.Update(func(tx *bolt.Tx) error {
		sb := tx.Bucket(bucketStoredBucket)
		if sb == nil {
			st = measureStoredTx(tx, bucket)
			return nil
		}
		if data := sb.Get([]byte(bucket)); data != nil {
			return json.Unmarshal(data, &st)
		}
		st = measureStoredTx(tx, bucket)
		data, err := json.Marshal(st)
		if err != nil {
			return err
		}
		return sb.Put([]byte(bucket), data)
	})
	return st, err
}

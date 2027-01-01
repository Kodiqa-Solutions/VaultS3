package lambda

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// LambdaEvent is the payload sent to the function URL.
type LambdaEvent struct {
	Event  S3Event `json:"event"`
	Object string  `json:"object,omitempty"` // base64-encoded body if IncludeBody
}

// S3Event matches the AWS S3 event notification JSON format.
type S3Event struct {
	Records []S3EventRecord `json:"Records"`
}

type S3EventRecord struct {
	EventVersion string   `json:"eventVersion"`
	EventSource  string   `json:"eventSource"`
	EventTime    string   `json:"eventTime"`
	EventName    string   `json:"eventName"`
	S3           S3Detail `json:"s3"`
}

type S3Detail struct {
	Bucket S3Bucket `json:"bucket"`
	Object S3Object `json:"object"`
}

type S3Bucket struct {
	Name string `json:"name"`
}

type S3Object struct {
	Key       string `json:"key"`
	Size      int64  `json:"size"`
	ETag      string `json:"eTag,omitempty"`
	VersionID string `json:"versionId,omitempty"`
}

type triggerJob struct {
	trigger   metadata.LambdaTrigger
	bucket    string
	key       string
	eventType string
	size      int64
	etag      string
	versionID string
}

// TriggerManager dispatches S3 events to lambda function URLs.
type TriggerManager struct {
	placement       storage.Placement
	store           metadata.StoreAPI
	engine          storage.Engine
	client          *http.Client
	workerCh        chan triggerJob
	wg              sync.WaitGroup
	maxResponseSize int64
	maxBodySize     int64
	maxWorkers      int
	// bodyDropWarned holds the IDs of triggers already reported for an
	// object too large to send with its body.
	bodyDropWarned sync.Map
}

// NewTriggerManager creates a new trigger manager.
func NewTriggerManager(store metadata.StoreAPI, engine storage.Engine, cfg config.LambdaConfig) *TriggerManager {
	return &TriggerManager{
		store:  store,
		engine: engine,
		// The function URL is checked when the trigger is saved, and again on
		// every dial (ssrfguard.go). Following a redirect would let it send
		// the call anywhere after the save-time check, so redirects are not
		// followed.
		client:          newFunctionClient(time.Duration(cfg.TimeoutSecs)*time.Second, false),
		workerCh:        make(chan triggerJob, cfg.QueueSize),
		maxResponseSize: cfg.MaxResponseSize,
		maxBodySize:     cfg.MaxBodySize,
		maxWorkers:      cfg.MaxWorkers,
	}
}

// Start launches worker goroutines.
func (m *TriggerManager) Start(ctx context.Context) {
	for i := 0; i < m.maxWorkers; i++ {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job, ok := <-m.workerCh:
					if !ok {
						return
					}
					m.executeTrigger(job)
				}
			}
		}()
	}
}

// Stop closes the work channel and waits for workers to drain.
func (m *TriggerManager) Stop() {
	close(m.workerCh)
	m.wg.Wait()
}

// QueueDepth returns the current number of pending jobs.
func (m *TriggerManager) QueueDepth() int {
	return len(m.workerCh)
}

// Dispatch checks lambda configs for the bucket and enqueues matching triggers.
func (m *TriggerManager) Dispatch(bucket, key, eventType string, size int64, etag, versionID string) {
	cfg, err := m.store.GetLambdaConfig(bucket)
	if err != nil {
		return // no lambda config for this bucket
	}

	for _, trigger := range cfg.Triggers {
		if !matchEvent(trigger.Events, eventType) {
			continue
		}
		if !matchFilter(trigger.Filters, key) {
			continue
		}

		job := triggerJob{
			trigger:   trigger,
			bucket:    bucket,
			key:       key,
			eventType: eventType,
			size:      size,
			etag:      etag,
			versionID: versionID,
		}

		// Non-blocking send — drop if queue is full
		select {
		case m.workerCh <- job:
		default:
			slog.Warn("lambda queue full, dropping trigger", "trigger_id", trigger.ID, "bucket", bucket, "key", key)
		}
	}
}

// defaultMaxBodySize is the server's body cap when the config sets none.
const defaultMaxBodySize = 10 << 20

func (m *TriggerManager) bodyCap() int64 {
	if m.maxBodySize > 0 {
		return m.maxBodySize
	}
	return defaultMaxBodySize
}

// openBody opens the data of the version the event names. In a bucket with
// versioning the versions live only in the version folder, so the plain path
// held the object from before versioning or nothing, and the function got
// other bytes than the ETag and version in its event say.
func (m *TriggerManager) openBody(job triggerJob) (io.ReadCloser, error) {
	if job.versionID == "" {
		r, _, err := m.engine.GetObject(job.bucket, job.key)
		return r, err
	}
	r, _, err := m.engine.GetObjectVersion(job.bucket, job.key, job.versionID)
	if err != nil && job.versionID == "null" {
		// An object from before versioning is the null version at the plain
		// path, as the S3 handler reads it.
		r, _, err = m.engine.GetObject(job.bucket, job.key)
	}
	return r, err
}

func (m *TriggerManager) executeTrigger(job triggerJob) {
	event := S3Event{
		Records: []S3EventRecord{{
			EventVersion: "2.1",
			EventSource:  "vaults3",
			EventTime:    time.Now().UTC().Format(time.RFC3339),
			EventName:    job.eventType,
			S3: S3Detail{
				Bucket: S3Bucket{Name: job.bucket},
				Object: S3Object{
					Key:       job.key,
					Size:      job.size,
					ETag:      job.etag,
					VersionID: job.versionID,
				},
			},
		}},
	}

	lambdaEvent := LambdaEvent{Event: event}

	// Include object body if configured
	if job.trigger.IncludeBody && job.eventType != "s3:ObjectRemoved:Delete" {
		maxBody := job.trigger.MaxBodySize
		if maxBody <= 0 {
			maxBody = 1 << 20 // 1MB default
		}
		// The trigger's limit is the bucket owner's choice, so the server's
		// own cap bounds it: the body is buffered several times per worker.
		limit := m.bodyCap()
		if maxBody > limit {
			maxBody = limit
		}
		if job.size > maxBody {
			// The function gets the event without the body it was set up to
			// receive. Said once per trigger, so a stream of large uploads
			// does not flood the log.
			if _, seen := m.bodyDropWarned.LoadOrStore(job.trigger.ID, true); !seen {
				slog.Warn("lambda trigger has include_body set, but the object is larger than the body cap, so it is sent without its body; raise max_body_size (the trigger's, and lambda.max_body_size, which bounds it) to include it. Reported once per trigger",
					"trigger_id", job.trigger.ID, "bucket", job.bucket, "key", job.key,
					"size", job.size, "cap", maxBody, "server_cap", limit)
			}
		} else {
			reader, err := m.openBody(job)
			if err == nil {
				data, err := io.ReadAll(io.LimitReader(reader, maxBody+1))
				reader.Close()
				if err == nil && int64(len(data)) <= maxBody {
					lambdaEvent.Object = base64.StdEncoding.EncodeToString(data)
				}
			}
		}
	}

	payload, err := json.Marshal(lambdaEvent)
	if err != nil {
		slog.Error("lambda error marshaling event", "trigger_id", job.trigger.ID, "error", err)
		return
	}

	resp, err := m.client.Post(job.trigger.FunctionURL, "application/json", bytes.NewReader(payload))
	if err != nil {
		slog.Error("lambda function call failed", "url", job.trigger.FunctionURL, "trigger_id", job.trigger.ID, "error", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		slog.Warn("lambda trigger returned error status", "trigger_id", job.trigger.ID, "status", resp.StatusCode, "url", job.trigger.FunctionURL)
		return
	}

	// A trigger saved before 5.0.0 may still name another bucket. Its output is
	// refused rather than written there: the write below bypasses IAM, object
	// lock and quotas, so it must never leave the bucket that fired it.
	if job.trigger.OutputBucket != "" && job.trigger.OutputBucket != job.bucket {
		slog.Warn("lambda output refused: output_bucket is not the trigger's own bucket",
			"trigger_id", job.trigger.ID, "bucket", job.bucket, "output_bucket", job.trigger.OutputBucket)
		return
	}

	// Store response as new object if output bucket is configured
	if job.trigger.OutputBucket != "" && job.trigger.OutputKeyTemplate != "" {
		responseBody, err := io.ReadAll(io.LimitReader(resp.Body, m.maxResponseSize))
		if err != nil {
			slog.Error("lambda error reading response", "trigger_id", job.trigger.ID, "error", err)
			return
		}

		outputKey := expandTemplate(job.trigger.OutputKeyTemplate, job.bucket, job.key)

		// The same key check as every other write: ".." and "./" segments
		// and the server's own folders. "./doc" overwrote doc, past its lock.
		if msg := storage.NewKeyProblem(outputKey); msg != "" {
			slog.Error("lambda output key refused", "trigger_id", job.trigger.ID, "key", outputKey, "reason", msg)
			return
		}
		sendCopies := func() {}
		defer func() { sendCopies() }() // once the locks are released
		defer storage.LockObjectKeyShared(job.trigger.OutputBucket, outputKey)()
		defer storage.LockCommit(job.trigger.OutputBucket, outputKey)()
		cur, err := m.store.GetObjectMetaConsistent(job.trigger.OutputBucket, outputKey)
		if err != nil && !errors.Is(err, metadata.ErrRecordNotFound) {
			slog.Error("lambda output not stored: cannot tell whether the output key is locked", "trigger_id", job.trigger.ID, "bucket", job.trigger.OutputBucket, "key", outputKey, "error", err)
			return
		}
		if err == nil && cur != nil &&
			(cur.LegalHold || (cur.RetentionMode != "" && cur.RetentionUntil > 0 && time.Now().UTC().Unix() < cur.RetentionUntil)) {
			slog.Error("lambda output not stored: the output key is locked", "trigger_id", job.trigger.ID, "bucket", job.trigger.OutputBucket, "key", outputKey)
			return
		}
		// The output is written as a plain object, so it is not written into
		// a bucket with versioning (that would corrupt its history) or over
		// a locked object. Asked under the commit lock, after the read above has
		// caught up with the cluster: versioning turned on
		// just before, with a delete marker or a version written meanwhile, had
		// the plain record replace the latest pointer.
		if v, _ := m.store.GetBucketVersioning(job.trigger.OutputBucket); v != "" {
			slog.Error("lambda output not stored: the output bucket has versioning, which lambda output does not support", "trigger_id", job.trigger.ID, "bucket", job.trigger.OutputBucket)
			return
		}

		contentType := resp.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/octet-stream"
		}

		written, etag, err := m.engine.PutObject(job.trigger.OutputBucket, outputKey, bytes.NewReader(responseBody), int64(len(responseBody)))
		if err != nil {
			slog.Error("lambda error storing output", "trigger_id", job.trigger.ID, "bucket", job.trigger.OutputBucket, "key", outputKey, "error", err)
			return
		}

		m.placement.NoteWritten(job.trigger.OutputBucket, outputKey, "", etag)

		// The metadata error used to be dropped, and the record carried no
		// ETag. A failed write left bytes no metadata refers to, which the
		// orphan reclaim later deletes, while the log said the output was stored.
		meta := metadata.ObjectMeta{
			Bucket:       job.trigger.OutputBucket,
			Key:          outputKey,
			ContentType:  contentType,
			Size:         written,
			ETag:         etag,
			LastModified: time.Now().Unix(),
		}
		err = metadata.ApplyDefaultRetention(m.store, &meta)
		if err == nil {
			err = m.store.PutObjectMeta(meta)
		}
		if err != nil {
			slog.Error("lambda error recording output metadata", "trigger_id", job.trigger.ID, "bucket", job.trigger.OutputBucket, "key", outputKey, "error", err)
			return
		}

		sendCopies = func() { m.placement.SendCopies(job.trigger.OutputBucket, outputKey, "", etag, written) }
		slog.Info("lambda trigger stored output", "trigger_id", job.trigger.ID, "bucket", job.trigger.OutputBucket, "key", outputKey, "bytes", len(responseBody))
	}
}

// SetPlacement wires how a cluster learns of data written here.
func (m *TriggerManager) SetPlacement(p storage.Placement) { m.placement = p }

// expandTemplate expands {bucket}, {key}, {ext} placeholders in the output key template.
func expandTemplate(tmpl, bucket, key string) string {
	ext := path.Ext(key)
	base := strings.TrimSuffix(key, ext)

	result := tmpl
	result = strings.ReplaceAll(result, "{bucket}", bucket)
	result = strings.ReplaceAll(result, "{key}", key)
	result = strings.ReplaceAll(result, "{base}", base)
	result = strings.ReplaceAll(result, "{ext}", ext)
	return result
}

// matchEvent checks if the actual event type matches any of the configured event patterns.
func matchEvent(patterns []string, actual string) bool {
	for _, p := range patterns {
		if p == actual {
			return true
		}
		if strings.HasSuffix(p, ":*") {
			prefix := p[:len(p)-1]
			if strings.HasPrefix(actual, prefix) {
				return true
			}
		}
		if p == "*" || p == "s3:*" {
			return true
		}
	}
	return false
}

// matchFilter checks if the key matches prefix/suffix filters.
func matchFilter(f metadata.LambdaTriggerFilter, key string) bool {
	if f.Prefix != "" && !strings.HasPrefix(key, f.Prefix) {
		return false
	}
	if f.Suffix != "" && !strings.HasSuffix(key, f.Suffix) {
		return false
	}
	return true
}

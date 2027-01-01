package scanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// ScanJob represents an object to be scanned.
type ScanJob struct {
	Bucket string
	Key    string
	Size   int64
	// VersionID and ETag name the object that was uploaded. Without an ETag the
	// key's current object is scanned.
	VersionID string
	ETag      string
}

// ScanResult records the result of a scan.
type ScanResult struct {
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	Status    string `json:"status"` // "clean", "infected", "error"
	Detail    string `json:"detail,omitempty"`
	ScannedAt int64  `json:"scanned_at"`
}

// Scanner posts uploaded objects to a configurable webhook for virus scanning.
type Scanner struct {
	placement        storage.Placement
	webhookURL       string
	quarantineBucket string
	failClosed       bool
	maxScanSize      int64
	timeout          time.Duration

	store  metadata.StoreAPI
	engine storage.Engine
	client *http.Client
	reap   func(bucket, key, versionID string)

	jobs    chan ScanJob
	results []ScanResult
	mu      sync.RWMutex

	wg     sync.WaitGroup
	cancel context.CancelFunc
}

// NewScanner creates a new virus scanner.
func NewScanner(store metadata.StoreAPI, engine storage.Engine, webhookURL string, workers int, timeoutSecs int, quarantineBucket string, failClosed bool, maxScanSize int64, queueSize int) *Scanner {
	if workers <= 0 {
		workers = 2
	}
	if queueSize <= 0 {
		queueSize = 256
	}
	return &Scanner{
		webhookURL:       webhookURL,
		quarantineBucket: quarantineBucket,
		failClosed:       failClosed,
		maxScanSize:      maxScanSize,
		timeout:          time.Duration(timeoutSecs) * time.Second,
		store:            store,
		engine:           engine,
		client:           &http.Client{Timeout: time.Duration(timeoutSecs) * time.Second},
		jobs:             make(chan ScanJob, queueSize),
	}
}

// Start launches scanner workers.
func (s *Scanner) Start(ctx context.Context, workers int) {
	ctx, s.cancel = context.WithCancel(ctx)
	for i := 0; i < workers; i++ {
		s.wg.Add(1)
		go s.worker(ctx)
	}
	slog.Info("scanner started", "workers", workers, "webhook", s.webhookURL)
}

// Stop shuts down the scanner gracefully.
func (s *Scanner) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
}

// Scan enqueues an object for scanning.
func (s *Scanner) Scan(job ScanJob) {
	if s.maxScanSize > 0 && job.Size > s.maxScanSize {
		return // skip files larger than max scan size
	}
	select {
	case s.jobs <- job:
	default:
		slog.Warn("scanner queue full, dropping scan", "bucket", job.Bucket, "key", job.Key)
	}
}

// QueueDepth returns the current number of pending scan jobs.
func (s *Scanner) QueueDepth() int {
	return len(s.jobs)
}

// RecentResults returns recent scan results.
func (s *Scanner) RecentResults(limit int) []ScanResult {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > len(s.results) {
		limit = len(s.results)
	}
	// Return most recent first
	start := len(s.results) - limit
	if start < 0 {
		start = 0
	}
	results := make([]ScanResult, limit)
	for i, j := 0, len(s.results)-1; i < limit && j >= start; i, j = i+1, j-1 {
		results[i] = s.results[j]
	}
	return results
}

// QuarantineList returns objects in the quarantine bucket.
func (s *Scanner) QuarantineList(store metadata.StoreAPI, engine storage.Engine) []map[string]interface{} {
	objects, _, _ := engine.ListObjects(s.quarantineBucket, "", "", 1000)
	var results []map[string]interface{}
	for _, obj := range objects {
		results = append(results, map[string]interface{}{
			"key":           obj.Key,
			"size":          obj.Size,
			"last_modified": obj.LastModified,
		})
	}
	return results
}

func (s *Scanner) worker(ctx context.Context) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.jobs:
			s.processJob(job)
		}
	}
}

func (s *Scanner) processJob(job ScanJob) {
	result := ScanResult{
		Bucket:    job.Bucket,
		Key:       job.Key,
		ScannedAt: time.Now().Unix(),
	}

	// Read the object: the version that was uploaded, whose data in a bucket with
	// versioning is not at the plain path. That was read whatever was uploaded.
	obj, err := s.record(job)
	if errors.Is(err, metadata.ErrRecordNotFound) {
		return // deleted or replaced since, and a replacement has its own scan
	}
	var reader storage.ReadSeekCloser
	var size int64
	if err == nil {
		reader, size, err = s.open(obj)
	}
	if err != nil {
		result.Status = "error"
		result.Detail = fmt.Sprintf("failed to read object: %v", err)
		s.addResult(result)
		return
	}
	defer reader.Close()

	// POST to webhook as multipart/form-data
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", job.Key)
	if err != nil {
		result.Status = "error"
		result.Detail = fmt.Sprintf("failed to create form: %v", err)
		s.addResult(result)
		return
	}

	if _, err := io.Copy(part, reader); err != nil {
		result.Status = "error"
		result.Detail = fmt.Sprintf("failed to read object data: %v", err)
		s.addResult(result)
		return
	}

	// Add metadata fields
	writer.WriteField("bucket", job.Bucket)
	writer.WriteField("key", job.Key)
	writer.WriteField("size", fmt.Sprintf("%d", size))
	writer.Close()

	req, err := http.NewRequest("POST", s.webhookURL, &body)
	if err != nil {
		result.Status = "error"
		result.Detail = fmt.Sprintf("failed to create request: %v", err)
		s.addResult(result)
		return
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := s.client.Do(req)
	if err != nil {
		// Webhook unreachable
		result.Status = "error"
		result.Detail = fmt.Sprintf("webhook unreachable: %v", err)
		s.addResult(result)

		if s.failClosed {
			// Move to quarantine on failure
			s.quarantine(obj, "webhook unreachable (fail-closed)")
		}
		return
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)

	switch {
	case resp.StatusCode == 200:
		// Clean
		result.Status = "clean"
		result.Detail = string(respBody)
	case resp.StatusCode == 406 || resp.StatusCode == 403:
		// Infected
		result.Status = "infected"
		result.Detail = string(respBody)
		s.quarantine(obj, string(respBody))
	default:
		result.Status = "error"
		result.Detail = fmt.Sprintf("webhook returned %d: %s", resp.StatusCode, string(respBody))
		if s.failClosed {
			s.quarantine(obj, result.Detail)
		}
	}

	s.addResult(result)
}

// An object is scanned once, so an infected one would stay if its record could
// not be read at that moment. Variables for tests.
var (
	lockReadTries = 24
	lockReadPause = 5 * time.Second
)

// record returns the record of the job's object, or ErrRecordNotFound when the
// key no longer holds it.
func (s *Scanner) record(job ScanJob) (*metadata.ObjectMeta, error) {
	var m *metadata.ObjectMeta
	var err error
	for try := 1; ; try++ {
		if job.VersionID == "" {
			m, err = s.store.GetObjectMetaConsistent(job.Bucket, job.Key)
		} else {
			m, err = metadata.VersionConsistent(s.store, job.Bucket, job.Key, job.VersionID)
		}
		if err == nil || errors.Is(err, metadata.ErrRecordNotFound) || try >= lockReadTries {
			break
		}
		time.Sleep(lockReadPause) // a cluster without a leader for a moment
	}
	if err != nil {
		return nil, err
	}
	if m == nil || m.DeleteMarker || (job.ETag != "" && (m.ETag != job.ETag || m.VersionID != job.VersionID)) {
		return nil, metadata.ErrRecordNotFound
	}
	return m, nil
}

// open reads an object's stored data.
func (s *Scanner) open(m *metadata.ObjectMeta) (storage.ReadSeekCloser, int64, error) {
	if m.VersionID == "" {
		return s.engine.GetObject(m.Bucket, m.Key)
	}
	r, size, err := s.engine.GetObjectVersion(m.Bucket, m.Key, m.VersionID)
	if err != nil && m.VersionID == "null" { // written before versioning
		return s.engine.GetObject(m.Bucket, m.Key)
	}
	return r, size, err
}

// SetPlacement wires how a cluster learns of data written here.
func (s *Scanner) SetPlacement(p storage.Placement) { s.placement = p }

// SetReaper wires the cluster hook that drops a quarantined object's data on the
// other nodes.
func (s *Scanner) SetReaper(fn func(bucket, key, versionID string)) { s.reap = fn }

// quarantine copies an object to the quarantine bucket and then removes it, if
// it is still the same object and not locked.
func (s *Scanner) quarantine(obj *metadata.ObjectMeta, reason string) {
	log := slog.With("bucket", obj.Bucket, "key", obj.Key, "version", obj.VersionID, "reason", reason)
	if err := s.engine.CreateBucketDir(s.quarantineBucket); err != nil {
		log.Error("scanner quarantine: no quarantine bucket, original kept", "error", err)
		return
	}
	_ = s.store.CreateBucket(s.quarantineBucket) // there already, but for the first time

	reader, size, err := s.open(obj)
	if err != nil {
		log.Error("scanner quarantine: failed to read", "error", err)
		return
	}
	defer reader.Close()

	// The original bucket and key are the key there. It has a record like any
	// other object, or the server would answer that it does not exist.
	q := *obj
	q.Bucket, q.Key = s.quarantineBucket, obj.Bucket+"/"+obj.Key
	if strings.HasSuffix(q.Key, "/") {
		q.Key = strings.TrimSuffix(q.Key, "/") + ".folder" // a key ending in / keeps no content
	}
	if obj.VersionID != "" {
		q.Key += "." + obj.VersionID // each version, not the last one over the others
	}
	q.VersionID, q.IsLatest, q.VectorClock, q.Tier = "", false, nil, ""
	q.LegalHold, q.RetentionMode, q.RetentionUntil = false, "", 0
	store := func() error {
		defer storage.LockObjectKeyShared(q.Bucket, q.Key)()
		defer storage.LockCommit(q.Bucket, q.Key)()
		n, _, err := s.engine.PutObject(q.Bucket, q.Key, reader, size)
		if err != nil {
			return err
		}
		if n != size {
			return fmt.Errorf("stored %d of %d bytes", n, size)
		}
		s.placement.NoteWritten(q.Bucket, q.Key, "", q.ETag)
		return s.store.PutObjectMeta(q)
	}
	err = store()
	if err != nil {
		// "a" in quarantine is in the way of "a/x", and the other way round:
		// anyone could keep an infected object in place like that.
		log.Warn("scanner quarantine: storing it under another name", "error", err)
		q.Key = fmt.Sprintf("%s.conflicts/%d-%s", obj.Bucket, time.Now().UnixNano(), strings.ReplaceAll(strings.Trim(obj.Key, "/"), "/", "_"))
		if len(q.Key) > 200 {
			q.Key = q.Key[:200]
		}
		if _, err = reader.Seek(0, io.SeekStart); err == nil {
			err = store()
		}
	}
	if err != nil {
		log.Error("scanner quarantine: failed to write, original kept", "error", err)
		return
	}
	s.placement.SendCopies(q.Bucket, q.Key, "", q.ETag, q.Size)

	// Only the object that was scanned and copied goes: a client may have
	// replaced it with a clean one meanwhile. And object lock holds here too.
	job := ScanJob{Bucket: obj.Bucket, Key: obj.Key, VersionID: obj.VersionID, ETag: obj.ETag}
	if _, err := s.record(job); err != nil && !errors.Is(err, metadata.ErrRecordNotFound) {
		log.Error("scanner quarantine: original kept, its record could not be read", "error", err)
		return
	}
	unlock := storage.LockCommit(obj.Bucket, obj.Key)
	defer unlock()
	cur, err := s.currentRecord(job)
	switch {
	case errors.Is(err, metadata.ErrRecordNotFound) || err == nil && !metadata.SameObject(obj, cur):
		log.Info("scanner quarantine: the object was replaced or deleted meanwhile")
		return
	case err != nil:
		log.Error("scanner quarantine: original kept, its record could not be read", "error", err)
		return
	case metadata.Locked(cur):
		log.Error("scanner quarantine: original kept, it is under object lock")
		return
	}
	if err := s.remove(cur); err != nil {
		log.Error("scanner quarantine: failed to delete original", "error", err)
		return
	}
	log.Warn("scanner quarantined object")
}

// currentRecord is record without the patience, for a caller with a lock.
func (s *Scanner) currentRecord(job ScanJob) (*metadata.ObjectMeta, error) {
	if job.VersionID == "" {
		return s.store.GetObjectMetaConsistent(job.Bucket, job.Key)
	}
	return metadata.VersionConsistent(s.store, job.Bucket, job.Key, job.VersionID)
}

// remove deletes exactly this object or version.
func (s *Scanner) remove(m *metadata.ObjectMeta) error {
	// The record goes first and the bytes after: a failed metadata delete
	// then leaves the object as it was instead of listed with its data gone.
	// Bytes a failed engine delete leaves behind are an orphan for the
	// reclaim scan; the copy in quarantine is already made.
	if m.VersionID == "" {
		if err := s.store.DeleteObjectMeta(m.Bucket, m.Key); err != nil {
			return err
		}
		if err := s.engine.DeleteObject(m.Bucket, m.Key); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("scanner quarantine: could not remove the original's data, left for the reclaim scan", "bucket", m.Bucket, "key", m.Key, "error", err)
		}
	} else {
		if err := metadata.DeleteVersion(s.store, m.Bucket, m.Key, m.VersionID); err != nil {
			return err
		}
		err := s.engine.DeleteObjectVersion(m.Bucket, m.Key, m.VersionID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("scanner quarantine: could not remove the original's data, left for the reclaim scan", "bucket", m.Bucket, "key", m.Key, "version", m.VersionID, "error", err)
		}
	}
	if s.reap != nil {
		s.reap(m.Bucket, m.Key, m.VersionID)
	}
	return nil
}

func (s *Scanner) addResult(r ScanResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results = append(s.results, r)
	// Keep last 1000 results
	if len(s.results) > 1000 {
		s.results = s.results[len(s.results)-1000:]
	}
}

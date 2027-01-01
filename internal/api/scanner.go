package api

import (
	"encoding/json"
	"net/http"

	"github.com/Kodiqa-Solutions/VaultS3/internal/scanner"
)

func (h *APIHandler) handleScannerStatus(w http.ResponseWriter, r *http.Request) {
	if h.scanner == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled": false,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"enabled":     true,
		"queue_depth": h.scanner.QueueDepth(),
		"recent":      h.scanner.RecentResults(20),
	})
}

func (h *APIHandler) handleQuarantineList(w http.ResponseWriter, r *http.Request) {
	if h.scanner == nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]interface{}{})
		return
	}

	objects := h.scanner.QuarantineList(h.store, h.engine)
	if objects == nil {
		objects = []map[string]interface{}{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(objects)
}

// SetScanner sets the scanner instance for API endpoints.
func (h *APIHandler) SetScanner(s *scanner.Scanner) {
	h.scanner = s
}

// scanUploaded queues a dashboard write for the virus scanner, as the S3 path
// does for every new object. Only the status page used the scanner before, so
// a file uploaded through the dashboard was never scanned or quarantined, even
// with fail_closed set, and was served to every reader.
func (h *APIHandler) scanUploaded(bucket, key string, size int64, versionID, etag string) {
	if h.scanner == nil {
		return
	}
	h.scanner.Scan(scanner.ScanJob{Bucket: bucket, Key: key, Size: size, VersionID: versionID, ETag: etag})
}

// objectCreated fires the hooks an S3 PUT fires for a new object (event
// notifications, replication, lambda triggers, the virus scan), in the same
// order. Dashboard writes call it once the object is stored and recorded.
func (h *APIHandler) objectCreated(bucket, key string, size int64, etag, versionID string) {
	const event = "s3:ObjectCreated:Put"
	if h.onNotification != nil {
		h.onNotification(event, bucket, key, size, etag, versionID)
	}
	if h.onReplication != nil {
		h.onReplication(event, bucket, key, size, etag, versionID)
	}
	if h.onLambda != nil {
		h.onLambda(event, bucket, key, size, etag, versionID)
	}
	h.scanUploaded(bucket, key, size, versionID, etag)
}

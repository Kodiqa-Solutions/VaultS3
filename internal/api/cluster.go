package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/cluster"
)

// forwardUpload streams a single uploaded file to the node that owns it (by hash
// ring), so dashboard-uploaded object data lands on the same node an S3 GET will
// proxy to. The owner stores it locally and records its metadata (which then
// replicates via Raft). Authenticated with an internally-minted admin token.
func (h *APIHandler) forwardUpload(client *http.Request, ownerAddr, bucket, key, contentType string, body io.Reader) (int64, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	done := make(chan struct{})
	// The caller goes on reading body if nothing of it was sent.
	defer func() { _ = pr.Close(); <-done }()

	// The owner is reached on its API port, which speaks TLS when the server
	// does, with the client every node-to-node call uses: their certificates
	// are often their own.
	u := fmt.Sprintf("%s://%s/api/v1/buckets/%s/upload", h.clusterScheme(), ownerAddr, url.PathEscape(bucket))
	// The key this node authorized, as it is. Sent only as a file name it was
	// quoted, and the owner read a tab in it as a folder: secret<tab>a.txt was
	// stored as secret/ta.txt, where the user may not write.
	u += "?key=" + url.QueryEscape(key)
	// For as long as the client sends, however large the file is, but not for an
	// owner that takes nothing more and does not answer.
	ctx, cancel := context.WithCancel(client.Context())
	defer cancel()
	stalled := time.AfterFunc(forwardPatience, cancel)
	defer stalled.Stop()
	body = &patientReader{r: body, stalled: stalled}
	go func() {
		defer close(done)
		hdr := make(textproto.MIMEHeader)
		hdr.Set("Content-Disposition", `form-data; name="file"; filename="`+headerSafe(key)+`"`)
		if contentType != "" {
			hdr.Set("Content-Type", contentType)
		}
		part, err := mw.CreatePart(hdr)
		if err != nil {
			pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, body); err != nil {
			pw.CloseWithError(err)
			return
		}
		mw.Close()
		pw.Close()
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, pr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	// This node has authorized the file for the user; the owner stores it.
	if tok, err := h.forwardSession(); err == nil {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set(ForwardedConsoleHeader, "1")
	req.Header.Set(forwardedByHeader, h.clusterSelfID)
	req.Header.Set(clusterSecretHeader, h.clusterSecret)
	req.Header.Set(cluster.ClientIPHeader, clientIPOf(client))
	resp, err := cluster.InterNodeClient(0).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		// The owner refused the file (quota, object lock, policy): the
		// caller's answer, not a server failure.
		var res []uploadResult
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&res); err == nil && len(res) > 0 && res[0].Error != "" {
			return 0, &ownerRefusal{msg: res[0].Error}
		}
		return 0, &ownerRefusal{msg: "the owner node refused the upload"}
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return 0, fmt.Errorf("owner upload returned %d: %s", resp.StatusCode, string(raw))
	}
	var res []uploadResult
	if err := json.NewDecoder(resp.Body).Decode(&res); err == nil && len(res) > 0 {
		return res[0].Size, nil
	}
	return 0, nil
}

// forwardedByHeader names the node a request was sent on by. The one that gets it
// handles it, even if its view of the cluster names another owner.
const forwardedByHeader = "X-VaultS3-Proxy"

// forwardPatience is how long the owner of a file may take to accept more of it, or
// to answer.
var forwardPatience = 2 * time.Minute

// patientReader stops the clock while it waits for the client, which may be slow.
type patientReader struct {
	r       io.Reader
	stalled *time.Timer
	n       int64
}

// answerPatience is how long the answer may take once size bytes were sent: with
// erasure coding the owner reads and writes the whole file again before it answers.
func answerPatience(size int64) time.Duration {
	return forwardPatience + time.Duration(size/(5<<20))*time.Second
}

func (p *patientReader) Read(b []byte) (int, error) {
	p.stalled.Stop()
	n, err := p.r.Read(b)
	p.n += int64(n)
	if err != nil {
		p.stalled.Reset(answerPatience(p.n))
	} else {
		p.stalled.Reset(forwardPatience)
	}
	return n, err
}

// countingReader counts what was read of a file.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// headerSafe writes a file name for a quoted header parameter. An owner that
// runs an older version takes the key from it.
func headerSafe(name string) string {
	var b strings.Builder
	for _, c := range []byte(name) {
		switch {
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "%%%02X", c)
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// ownerRefusal is a forwarded upload the owner node refused with 403, so the
// file is answered 403 here too.
type ownerRefusal struct{ msg string }

func (e *ownerRefusal) Error() string { return e.msg }

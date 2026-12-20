package api

import (
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

// forwardUpload streams a single uploaded file to the node that owns it (by hash
// ring), so dashboard-uploaded object data lands on the same node an S3 GET will
// proxy to. The owner stores it locally and records its metadata (which then
// replicates via Raft). Authenticated with an internally-minted admin token.
func (h *APIHandler) forwardUpload(ownerAddr, bucket, key, contentType string, body io.Reader) (int64, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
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

	// The owner is reached on its API port, which speaks TLS when the server
	// does. This used to be plain http whatever the configuration, so every
	// forwarded dashboard upload failed on a TLS cluster.
	scheme := "http"
	if h.cfg != nil && h.cfg.Server.TLS.Enabled {
		scheme = "https"
	}
	u := fmt.Sprintf("%s://%s/api/v1/buckets/%s/upload", scheme, ownerAddr, url.PathEscape(bucket))
	// The key this node authorized, as it is. Sent only as a file name it was
	// quoted, and the owner read a tab in it as a folder: secret<tab>a.txt was
	// stored as secret/ta.txt, where the user may not write.
	u += "?key=" + url.QueryEscape(key)
	req, err := http.NewRequest(http.MethodPost, u, pr)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if tok, err := h.jwtService().Generate("admin", time.Hour); err == nil {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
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

package server

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/api"
	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/metadata"
	"github.com/Kodiqa-Solutions/VaultS3/internal/s3"
	"github.com/Kodiqa-Solutions/VaultS3/internal/storage"
)

// copyFetchPatience is how long a node may take to answer, or to send more.
var copyFetchPatience = 20 * time.Second

// copyFetcher reads an object's data from another node that holds it, for a copy
// made on a node that does not.
func copyFetcher(engine storage.Engine, nodeAddrs func() map[string]string, cfg *config.Config) s3.FetchCopyFunc {
	scheme := "http"
	if cfg.Server.TLS.Enabled {
		scheme = "https"
	}
	return func(ctx context.Context, meta metadata.ObjectMeta, offset, length int64) (storage.ReadSeekCloser, int64, error) {
		err := errors.New("no other node holds it")
		// First a node that has recorded its file as this object. Without such
		// a record the file may be the one this object replaced.
		for _, recorded := range []bool{true, false} {
			for id, addr := range nodeAddrs() {
				if id == cfg.Cluster.NodeID || addr == "" {
					continue
				}
				f := copyFetch{engine: engine, base: scheme + "://" + addr, secret: cfg.Cluster.Secret, meta: meta, recorded: recorded, encrypted: cfg.Encryption.Enabled}
				rc, size, ferr := f.run(ctx, offset, length)
				if ferr == nil {
					return rc, size, nil
				}
				if ctx.Err() != nil {
					return nil, 0, ctx.Err()
				}
				err = fmt.Errorf("node %s: %w", id, ferr)
			}
		}
		return nil, 0, err
	}
}

type copyFetch struct {
	engine       storage.Engine
	base, secret string
	meta         metadata.ObjectMeta
	recorded     bool // only a file recorded as this object
	encrypted    bool // by the server: an ETag is not the MD5 of the content
}

func (f copyFetch) run(ctx context.Context, offset, length int64) (storage.ReadSeekCloser, int64, error) {
	q := url.Values{"bucket": {f.meta.Bucket}, "key": {f.meta.Key}}
	if f.meta.VersionID != "" {
		q.Set("version", f.meta.VersionID)
	}
	part := f.recorded && length >= 0 // an unrecorded file is judged by all of it
	if part {
		q.Set("range", fmt.Sprintf("%d,%d", offset, length))
	}
	// A node that is frozen accepts the connection and never answers, or stops in
	// the middle: give up on it, and go on with the next one.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stalled := time.AfterFunc(copyFetchPatience, cancel)
	defer stalled.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.base+"/cluster/replica-get?"+q.Encode(), nil)
	if err != nil {
		return nil, 0, err
	}
	if f.secret != "" {
		req.Header.Set("X-Cluster-Secret", f.secret)
	}
	resp, err := replClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	if f.meta.VersionID != "" && resp.Header.Get(api.CopyVersionHeader) != f.meta.VersionID {
		return nil, 0, errors.New("it did not answer for this version")
	}
	size := resp.ContentLength
	whole := resp.Header.Get(api.CopySizeHeader)
	if whole != "" {
		if size, err = strconv.ParseInt(whole, 10, 64); err != nil {
			return nil, 0, err
		}
	} else {
		offset = 0
	}
	etag := resp.Header.Get(api.CopyETagHeader)
	switch {
	case etag != "" && etag != f.meta.ETag:
		return nil, 0, errors.New("its copy is another object")
	case etag == "" && f.recorded:
		return nil, 0, errors.New("it has no record of which object its copy is")
	case f.meta.SSECustomerKeyMD5 == "" && size != f.meta.Size: // an SSE-C object is stored larger
		return nil, 0, errors.New("its copy has another size")
	}
	// The ETag of an object uploaded in one piece is the MD5 of its content,
	// unless the server encrypts it.
	want := strings.Trim(f.meta.ETag, `"`)
	checkable := !f.encrypted && len(want) == 2*md5.Size && resp.Header.Get(api.BucketEncryptedHeader) != "1" && f.meta.SSECustomerKeyMD5 == ""
	if etag == "" && !checkable && (f.meta.VersionID == "" || f.meta.VersionID == "null") {
		// It may be what this object replaced. Other version IDs are used once.
		return nil, 0, errors.New("nothing proves that its copy is this object")
	}
	if free, ok := storage.FreeBytes(f.engine.DataDir()); ok && resp.ContentLength > 0 && uint64(resp.ContentLength) > free/2 {
		return nil, 0, errors.New("not enough free disk space here to hold it for the copy")
	}
	sum := md5.New()
	staged, err := storage.StageCopy(f.engine.DataDir(), io.TeeReader(progressReader{resp.Body, stalled}, sum), resp.ContentLength)
	if err != nil {
		return nil, 0, err
	}
	if etag == "" && checkable && want != hex.EncodeToString(sum.Sum(nil)) {
		staged.Close()
		return nil, 0, errors.New("its copy has other content")
	}
	rc, err := staged.Open()
	if err != nil {
		staged.Close()
		return nil, 0, err
	}
	if whole != "" {
		return &partOfCopy{ReadSeekCloser: rc, from: offset, size: size}, size, nil
	}
	return rc, size, nil
}

// partOfCopy is a file of size bytes of which only those from from on are here.
type partOfCopy struct {
	storage.ReadSeekCloser
	from, size int64
}

func (p *partOfCopy) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekStart {
		if offset < p.from {
			return 0, errors.New("that part of the file was not fetched")
		}
		offset -= p.from
	} else if whence == io.SeekEnd {
		return 0, errors.New("the end of the file was not fetched")
	}
	n, err := p.ReadSeekCloser.Seek(offset, whence)
	return n + p.from, err
}

// progressReader puts the timer back with every read that brings something.
type progressReader struct {
	r io.Reader
	t *time.Timer
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.t.Reset(copyFetchPatience)
	}
	return n, err
}

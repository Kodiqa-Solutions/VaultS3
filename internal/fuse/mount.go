//go:build !windows

package fuse

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	gofuse "github.com/hanwen/go-fuse/v2/fuse"
)

type MountConfig struct {
	Endpoint        string
	AccessKey       string
	SecretKey       string
	Bucket          string
	Region          string
	CacheSizeMB     int // block cache size in MB, default 64, 0 = disabled
	MetadataTTLSecs int // metadata cache TTL in seconds, default 5
}

type VaultFS struct {
	fs.Inode
	cfg        MountConfig
	client     *http.Client
	blockCache *BlockCache
	metaCache  *MetaCache
}

func Mount(mountpoint string, cfg MountConfig) (*gofuse.Server, error) {
	if cfg.CacheSizeMB == 0 {
		cfg.CacheSizeMB = 64
	}
	if cfg.MetadataTTLSecs == 0 {
		cfg.MetadataTTLSecs = 5
	}

	var blockCache *BlockCache
	if cfg.CacheSizeMB > 0 {
		blockCache = NewBlockCache(int64(cfg.CacheSizeMB) * 1024 * 1024)
	}
	headTTL := time.Duration(cfg.MetadataTTLSecs) * time.Second
	listTTL := headTTL / 2
	if listTTL < time.Second {
		listTTL = time.Second
	}
	metaCache := NewMetaCache(headTTL, listTTL)

	root := &VaultFS{
		cfg:        cfg,
		client:     &http.Client{Timeout: 30 * time.Second},
		blockCache: blockCache,
		metaCache:  metaCache,
	}

	opts := &fs.Options{
		MountOptions: gofuse.MountOptions{
			FsName: "vaults3",
			Name:   "vaults3",
		},
	}

	server, err := fs.Mount(mountpoint, root, opts)
	if err != nil {
		return nil, fmt.Errorf("mount: %w", err)
	}

	return server, nil
}

// Readdir lists objects as files/directories in the bucket.
func (v *VaultFS) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	prefix := v.getPrefix()

	objects, err := v.listObjects(prefix, "/")
	if err != nil {
		return nil, syscall.EIO
	}

	var entries []gofuse.DirEntry
	seen := make(map[string]bool)

	for _, obj := range objects {
		name := strings.TrimPrefix(obj.key, prefix)
		if name == "" {
			continue
		}

		if obj.isPrefix {
			dirName := strings.TrimSuffix(name, "/")
			if dirName != "" && !seen[dirName] {
				entries = append(entries, gofuse.DirEntry{
					Name: dirName,
					Mode: syscall.S_IFDIR,
				})
				seen[dirName] = true
			}
		} else {
			if !seen[name] {
				entries = append(entries, gofuse.DirEntry{
					Name: name,
					Mode: syscall.S_IFREG,
				})
				seen[name] = true
			}
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})

	return fs.NewListDirStream(entries), 0
}

// Lookup finds a child entry.
func (v *VaultFS) Lookup(ctx context.Context, name string, out *gofuse.EntryOut) (*fs.Inode, syscall.Errno) {
	prefix := v.getPrefix()
	fullKey := prefix + name
	ttl := time.Duration(v.cfg.MetadataTTLSecs) * time.Second

	// Check if it's a directory (has objects with this prefix)
	if v.dirExists(fullKey + "/") {
		child := &VaultFS{cfg: v.cfg, client: v.client, blockCache: v.blockCache, metaCache: v.metaCache}
		out.Mode = syscall.S_IFDIR | 0755
		out.SetAttrTimeout(ttl)
		out.SetEntryTimeout(ttl)
		return v.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFDIR}), 0
	}

	// Check if it's a file
	size, etag, err := v.headObject(fullKey)
	if err != nil {
		return nil, syscall.ENOENT
	}

	child := &VaultFile{cfg: v.cfg, client: v.client, key: fullKey, size: size, etag: etag, blockCache: v.blockCache, metaCache: v.metaCache}
	out.Mode = syscall.S_IFREG | 0644
	out.Size = uint64(size)
	out.SetAttrTimeout(ttl)
	out.SetEntryTimeout(ttl)
	return v.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFREG}), 0
}

func (v *VaultFS) Getattr(ctx context.Context, fh fs.FileHandle, out *gofuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFDIR | 0755
	out.SetTimeout(time.Duration(v.cfg.MetadataTTLSecs) * time.Second)
	return 0
}

func (v *VaultFS) getPrefix() string {
	path := v.Path(nil)
	if path == "" {
		return ""
	}
	return path + "/"
}

type objectEntry struct {
	key      string
	size     int64
	isPrefix bool
}

func (v *VaultFS) listObjects(prefix, delimiter string) ([]objectEntry, error) {
	// Check metadata cache first
	if objs, ok := v.metaCache.GetList(v.cfg.Bucket, prefix, delimiter); ok {
		return objs, nil
	}

	entries, err := v.doListObjects(prefix, delimiter)
	if err != nil {
		return nil, err
	}
	v.metaCache.PutList(v.cfg.Bucket, prefix, delimiter, entries)
	return entries, nil
}

// dirExists reports whether anything is stored under prefix, so that a name
// can be shown as a folder. One entry answers that: Lookup used to list the
// whole folder, every page of it, for each name the kernel looked up, and a
// stat in a folder of a million keys read all of them. A cached full listing
// is used when there is one. An error counts as no folder, as before, and the
// name is then tried as a file.
func (v *VaultFS) dirExists(prefix string) bool {
	if objs, ok := v.metaCache.GetList(v.cfg.Bucket, prefix, "/"); ok {
		return len(objs) > 0
	}
	entries, _, _, err := v.listPage(prefix, "/", "", 1)
	return err == nil && len(entries) > 0
}

// maxListPages bounds how many ListObjectsV2 pages one directory listing
// follows, so a server that kept answering IsTruncated with a fresh token
// cannot keep a Readdir running for ever. At 1000 keys a page it is 10 million
// entries.
const maxListPages = 10000

// doListObjects lists every key and common prefix under prefix. It used to
// read only the first page of 1000, so ls, cp -r and rsync on the mount
// silently missed the rest of a larger folder.
func (v *VaultFS) doListObjects(prefix, delimiter string) ([]objectEntry, error) {
	var entries []objectEntry
	token := ""
	for page := 0; ; page++ {
		if page >= maxListPages {
			return nil, syscall.EIO
		}
		pageEntries, next, truncated, err := v.listPage(prefix, delimiter, token, 1000)
		if err != nil {
			return nil, err
		}
		entries = append(entries, pageEntries...)
		if !truncated {
			return entries, nil
		}
		// A truncated page without a new token cannot be continued. Showing
		// what arrived would be the same silent partial listing, so it is an
		// error instead.
		if next == "" || next == token {
			return nil, syscall.EIO
		}
		token = next
	}
}

// listPage sends one ListObjectsV2 request and returns its entries, the token
// for the next page and whether the listing was truncated. maxKeys is the
// page size asked for.
func (v *VaultFS) listPage(prefix, delimiter, token string, maxKeys int) ([]objectEntry, string, bool, error) {
	params := url.Values{}
	params.Set("list-type", "2")
	if prefix != "" {
		params.Set("prefix", prefix)
	}
	if delimiter != "" {
		params.Set("delimiter", delimiter)
	}
	params.Set("max-keys", strconv.Itoa(maxKeys))
	if token != "" {
		params.Set("continuation-token", token)
	}

	reqURL, err := s3URL(v.cfg, "")
	if err != nil {
		return nil, "", false, err
	}
	req, err := http.NewRequest("GET", reqURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, "", false, err
	}
	signRequest(req, v.cfg.AccessKey, v.cfg.SecretKey, v.cfg.Region)

	resp, err := v.client.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", false, err
	}
	// An error answer is XML too, and read as a listing it looked like an
	// empty directory.
	if resp.StatusCode != http.StatusOK {
		return nil, "", false, statusErrno(resp.StatusCode)
	}
	content := string(body)

	var entries []objectEntry

	// Keys arrive XML-escaped, so "a&b" is listed as "a&amp;b" and has to be
	// unescaped before it names a file.
	for _, match := range extractXMLValues(content, "Key") {
		entries = append(entries, objectEntry{key: html.UnescapeString(match)})
	}
	for _, match := range extractXMLValues(content, "Prefix") {
		match = html.UnescapeString(match)
		if match != prefix {
			entries = append(entries, objectEntry{key: match, isPrefix: true})
		}
	}

	truncated := false
	if vals := extractXMLValues(content, "IsTruncated"); len(vals) > 0 {
		truncated = strings.TrimSpace(vals[0]) == "true"
	}
	next := ""
	if vals := extractXMLValues(content, "NextContinuationToken"); len(vals) > 0 {
		next = html.UnescapeString(strings.TrimSpace(vals[0]))
	}
	return entries, next, truncated, nil
}

func (v *VaultFS) headObject(key string) (int64, string, error) {
	// Check metadata cache first
	if size, etag, ok := v.metaCache.GetHead(v.cfg.Bucket, key); ok {
		return size, etag, nil
	}

	size, etag, err := v.doHeadObject(key)
	if err != nil {
		return 0, "", err
	}
	v.metaCache.PutHead(v.cfg.Bucket, key, size, etag)
	return size, etag, nil
}

// doHeadObject returns the size and the ETag of an object. The ETag names the
// version the file's blocks are cached and fetched under.
func (v *VaultFS) doHeadObject(key string) (int64, string, error) {
	reqURL, err := s3URL(v.cfg, key)
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequest("HEAD", reqURL, nil)
	if err != nil {
		return 0, "", err
	}
	signRequest(req, v.cfg.AccessKey, v.cfg.SecretKey, v.cfg.Region)

	resp, err := v.client.Do(req)
	if err != nil {
		return 0, "", err
	}
	resp.Body.Close()

	if resp.StatusCode != 200 {
		return 0, "", statusErrno(resp.StatusCode)
	}

	return resp.ContentLength, resp.Header.Get("ETag"), nil
}

// VaultFile represents a file in the FUSE filesystem.
type VaultFile struct {
	fs.Inode
	cfg        MountConfig
	client     *http.Client
	key        string
	blockCache *BlockCache
	metaCache  *MetaCache

	mu    sync.Mutex
	size  int64
	etag  string // version seen by Lookup, empty for a file made by Create
	stale bool   // a read found the object changed, so size and etag are old
}

// version returns the size and ETag the file is read under. When a read found
// that another client overwrote the object, they are fetched again first:
// the kernel keeps this inode for the entry timeout and opens it again without
// a Lookup, so every open in that window used to ask for the old version and
// fail with EIO instead of reading the new one. If the object cannot be read
// now, the old values are kept and the error is returned.
func (f *VaultFile) version() (int64, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stale {
		size, etag, err := f.fs().doHeadObject(f.key)
		if err != nil {
			return f.size, f.etag, err
		}
		f.metaCache.PutHead(f.cfg.Bucket, f.key, size, etag)
		f.size, f.etag, f.stale = size, etag, false
	}
	return f.size, f.etag, nil
}

// fs returns a VaultFS that only carries what doHeadObject needs.
func (f *VaultFile) fs() *VaultFS {
	return &VaultFS{cfg: f.cfg, client: f.client, blockCache: f.blockCache, metaCache: f.metaCache}
}

// markStale records that the object no longer has the ETag etag. It is
// ignored when the file already moved on to another version.
func (f *VaultFile) markStale(etag string) {
	f.mu.Lock()
	changed := !f.stale && f.etag == etag
	if changed {
		f.stale = true
	}
	f.mu.Unlock()
	// The kernel caches the file's size for the attribute timeout, so after
	// an overwrite with a different length it would cut a read of the new
	// version short, or ask past its end. Telling it to forget the
	// attributes and cached pages makes it call Getattr again. It is sent
	// from a goroutine because the kernel may wait on the read request that
	// found the change, and it is only possible on a mounted inode.
	if changed && f.StableAttr().Ino != 0 {
		go f.NotifyContent(0, 0)
	}
}

func (f *VaultFile) Getattr(ctx context.Context, fh fs.FileHandle, out *gofuse.AttrOut) syscall.Errno {
	// An error keeps the last known size, as before: an open handle may
	// still be asking, and the next open reports the failure.
	size, _, _ := f.version()
	out.Mode = syscall.S_IFREG | 0644
	out.Size = uint64(size)
	out.SetTimeout(time.Duration(f.cfg.MetadataTTLSecs) * time.Second)
	return 0
}

func (f *VaultFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	size, etag, err := f.version()
	if err != nil {
		return nil, 0, toErrno(err)
	}
	return f.handle(size, etag), 0, 0
}

func (f *VaultFile) handle(size int64, etag string) *VaultFileHandle {
	return &VaultFileHandle{cfg: f.cfg, client: f.client, key: f.key, size: size, etag: etag, blockCache: f.blockCache, metaCache: f.metaCache, file: f}
}

func (f *VaultFile) Read(ctx context.Context, fh fs.FileHandle, dest []byte, off int64) (gofuse.ReadResult, syscall.Errno) {
	h, ok := fh.(*VaultFileHandle)
	if !ok {
		size, etag, err := f.version()
		if err != nil {
			return nil, toErrno(err)
		}
		h = f.handle(size, etag)
	}
	return h.Read(ctx, dest, off)
}

// VaultFileHandle manages reading from a remote object.
type VaultFileHandle struct {
	cfg        MountConfig
	client     *http.Client
	key        string
	size       int64
	etag       string
	blockCache *BlockCache
	metaCache  *MetaCache
	file       *VaultFile // the inode it was opened on, nil in some tests
}

// fetch reads one range and, when it finds that the object was overwritten
// since the handle was opened, drops what the mount cached about that old
// version (only that one, so a handle that keeps retrying does not throw away
// what newer opens cached). The
// handle itself keeps failing with ESTALE, since going on with the new
// version would hand the reader a mix of two objects, but the next open, and
// the next Lookup, then see the new version at once instead of the old HEAD
// answer for the rest of the metadata TTL.
func (h *VaultFileHandle) fetch(start, end int64) ([]byte, error) {
	data, err := h.fetchRange(start, end)
	if errors.Is(err, syscall.ESTALE) {
		if h.blockCache != nil {
			h.blockCache.InvalidateVersion(h.cfg.Bucket, h.key, h.etag)
		}
		if h.metaCache != nil {
			h.metaCache.InvalidateHeadVersion(h.cfg.Bucket, h.key, h.etag)
		}
		if h.file != nil {
			h.file.markStale(h.etag)
		}
	}
	return data, err
}

func (h *VaultFileHandle) Read(ctx context.Context, dest []byte, off int64) (gofuse.ReadResult, syscall.Errno) {
	if off >= h.size {
		return gofuse.ReadResultData(nil), 0
	}

	end := off + int64(len(dest))
	if end > h.size {
		end = h.size
	}

	// If no block cache, do a direct range request
	if h.blockCache == nil {
		data, err := h.fetch(off, end-1)
		if err != nil {
			return nil, toErrno(err)
		}
		return gofuse.ReadResultData(data), 0
	}

	// Block-aligned cache reads
	result := make([]byte, 0, end-off)
	pos := off

	for pos < end {
		blockIdx := pos / defaultBlockSize
		blockStart := blockIdx * defaultBlockSize
		blockEnd := blockStart + defaultBlockSize
		if blockEnd > h.size {
			blockEnd = h.size
		}

		block := h.blockCache.Get(h.cfg.Bucket, h.key, h.etag, blockIdx)
		if block == nil {
			fetched, err := h.fetch(blockStart, blockEnd-1)
			if err != nil {
				return nil, toErrno(err)
			}
			h.blockCache.Put(h.cfg.Bucket, h.key, h.etag, blockIdx, fetched)
			block = fetched
		}

		sliceStart := pos - blockStart
		sliceEnd := end - blockStart
		if sliceEnd > int64(len(block)) {
			sliceEnd = int64(len(block))
		}
		result = append(result, block[sliceStart:sliceEnd]...)
		pos = blockStart + sliceEnd
	}

	return gofuse.ReadResultData(result), 0
}

// fetchRange fetches bytes [start, end] inclusive from the server.
//
// The status is checked before the body is used. It used to be ignored, so a
// 403 or 404 answer had its XML error document served, and cached, as the
// file's contents.
//
// When the version is known, the range is asked with If-Match and the answer's
// ETag is checked too. Without that, a read after another client overwrote the
// object took bytes of the new version for a file whose size and cached
// blocks came from the old one, and cached them under the old one. ESTALE
// tells the reader to open the file again.
func (h *VaultFileHandle) fetchRange(start, end int64) ([]byte, error) {
	reqURL, err := s3URL(h.cfg, h.key)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("GET", reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	if h.etag != "" {
		req.Header.Set("If-Match", h.etag)
	}
	signRequest(req, h.cfg.AccessKey, h.cfg.SecretKey, h.cfg.Region)

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPreconditionFailed && h.etag != "" {
		return nil, syscall.ESTALE
	}
	if (resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK) && h.etag != "" {
		if got := resp.Header.Get("ETag"); got != "" && normalizeETag(got) != normalizeETag(h.etag) {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			return nil, syscall.ESTALE
		}
	}

	switch resp.StatusCode {
	case http.StatusPartialContent:
		return io.ReadAll(io.LimitReader(resp.Body, end-start+1))
	case http.StatusOK:
		// The server ignored the range and sent the whole object, so take the
		// part that was asked for.
		if _, err := io.CopyN(io.Discard, resp.Body, start); err != nil {
			return nil, syscall.EIO
		}
		return io.ReadAll(io.LimitReader(resp.Body, end-start+1))
	default:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, statusErrno(resp.StatusCode)
	}
}

// normalizeETag drops the quotes and a weak marker, so a server that quotes
// its ETags differently from another node (an erasure object served by a node
// before 5.0.23, say) is not taken for a changed object.
func normalizeETag(etag string) string {
	etag = strings.TrimSpace(etag)
	etag = strings.TrimPrefix(etag, "W/")
	return strings.Trim(etag, "\"")
}

// statusErrno maps an S3 error status to the errno a filesystem caller
// understands.
func statusErrno(status int) syscall.Errno {
	switch status {
	case http.StatusNotFound:
		return syscall.ENOENT
	case http.StatusForbidden, http.StatusUnauthorized:
		return syscall.EACCES
	default:
		return syscall.EIO
	}
}

// toErrno keeps an errno that statusErrno chose and turns anything else, such
// as a network failure, into EIO.
func toErrno(err error) syscall.Errno {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return syscall.EIO
}

// s3URL builds the URL of the mounted bucket, or of an object in it when key
// is not empty. Formatting the key into a string let the first '?' end the
// path and a '#' start a fragment, so removing "a?b" deleted "a". The escaped
// path is exactly what signRequest canonicalizes, so the bytes on the wire and
// the signed path are the same.
func s3URL(cfg MountConfig, key string) (string, error) {
	u, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil {
		return "", fmt.Errorf("invalid endpoint: %w", err)
	}
	p := strings.TrimRight(u.Path, "/") + "/" + cfg.Bucket
	if key != "" {
		p += "/" + key
	}
	u.Path = p
	u.RawPath = uriEncodePath(p)
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

// Write support — creates/updates objects in VaultS3.
func (v *VaultFS) Create(ctx context.Context, name string, flags uint32, mode uint32, out *gofuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	prefix := v.getPrefix()
	fullKey := prefix + name

	wh := &VaultWriteHandle{
		cfg:        v.cfg,
		client:     v.client,
		key:        fullKey,
		blockCache: v.blockCache,
		metaCache:  v.metaCache,
	}

	child := &VaultFile{cfg: v.cfg, client: v.client, key: fullKey, size: 0, blockCache: v.blockCache, metaCache: v.metaCache}
	out.Mode = syscall.S_IFREG | 0644
	inode := v.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFREG})

	return inode, wh, 0, 0
}

type VaultWriteHandle struct {
	cfg        MountConfig
	client     *http.Client
	key        string
	mu         sync.Mutex
	data       []byte
	blockCache *BlockCache
	metaCache  *MetaCache
}

// maxWriteSize is the largest object a single PUT can store in S3, 5 GiB. The
// whole file is held in memory until it is flushed, so a write that would
// reach past it is refused rather than allocated.
const maxWriteSize = 5 << 30

// Write places data at off, as a write to a local file does. It used to append
// whatever arrived, so a kernel that delivered writes out of order, or a
// program that seeked back to patch a header, produced a corrupted object.
// A write past the current end leaves a gap of zero bytes.
func (wh *VaultWriteHandle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	if off < 0 {
		return 0, syscall.EINVAL
	}
	end := off + int64(len(data))
	if end > maxWriteSize {
		return 0, syscall.EFBIG
	}
	wh.mu.Lock()
	defer wh.mu.Unlock()
	if end > int64(len(wh.data)) {
		if end > int64(cap(wh.data)) {
			grown := make([]byte, end, max(end, 2*int64(cap(wh.data))))
			copy(grown, wh.data)
			wh.data = grown
		} else {
			wh.data = wh.data[:end]
		}
	}
	copy(wh.data[off:end], data)
	return uint32(len(data)), 0
}

func (wh *VaultWriteHandle) Flush(ctx context.Context) syscall.Errno {
	wh.mu.Lock()
	defer wh.mu.Unlock()
	if len(wh.data) == 0 {
		return 0
	}

	reqURL, err := s3URL(wh.cfg, wh.key)
	if err != nil {
		return syscall.EIO
	}
	req, err := http.NewRequest("PUT", reqURL, bytes.NewReader(wh.data))
	if err != nil {
		return syscall.EIO
	}
	req.ContentLength = int64(len(wh.data))
	signRequest(req, wh.cfg.AccessKey, wh.cfg.SecretKey, wh.cfg.Region)

	resp, err := wh.client.Do(req)
	if err != nil {
		return syscall.EIO
	}
	resp.Body.Close()

	if resp.StatusCode != 200 {
		return statusErrno(resp.StatusCode)
	}

	// Invalidate caches for this key
	if wh.blockCache != nil {
		wh.blockCache.Invalidate(wh.cfg.Bucket, wh.key)
	}
	wh.metaCache.InvalidateObject(wh.cfg.Bucket, wh.key)

	return 0
}

func (wh *VaultWriteHandle) Release(ctx context.Context) syscall.Errno {
	return 0
}

// Unlink deletes a file.
func (v *VaultFS) Unlink(ctx context.Context, name string) syscall.Errno {
	prefix := v.getPrefix()
	fullKey := prefix + name

	reqURL, err := s3URL(v.cfg, fullKey)
	if err != nil {
		return syscall.EIO
	}
	req, err := http.NewRequest("DELETE", reqURL, nil)
	if err != nil {
		return syscall.EIO
	}
	signRequest(req, v.cfg.AccessKey, v.cfg.SecretKey, v.cfg.Region)

	resp, err := v.client.Do(req)
	if err != nil {
		return syscall.EIO
	}
	resp.Body.Close()

	// Invalidate caches
	if v.blockCache != nil {
		v.blockCache.Invalidate(v.cfg.Bucket, fullKey)
	}
	v.metaCache.InvalidateObject(v.cfg.Bucket, fullKey)

	// A refused delete reported success, so rm said the file was gone while
	// it was still there.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return statusErrno(resp.StatusCode)
	}
	return 0
}

// signRequest adds SigV4 headers to a request (simplified).
func signRequest(req *http.Request, accessKey, secretKey, region string) {
	if region == "" {
		region = "us-east-1"
	}
	now := time.Now().UTC()
	datestamp := now.Format("20060102")
	amzdate := now.Format("20060102T150405Z")

	req.Header.Set("X-Amz-Date", amzdate)
	req.Header.Set("Host", req.URL.Host)

	canonicalURI := uriEncodePath(req.URL.Path)
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	// The server rebuilds the canonical query with strict SigV4 encoding (a
	// space is %20). url.Values.Encode writes '+', so listing a directory
	// whose name holds a space failed its signature check.
	canonicalQuery := canonicalQueryString(req.URL.Query())

	payloadHash := "UNSIGNED-PAYLOAD"
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	// Every x-amz-* header is signed, as AWS expects: the server refuses an
	// unsigned one. (It still allows X-Amz-Content-Sha256 unsigned, since the
	// signature covers it on the payload hash line, so 5.0.8 mounts that sent
	// it unlisted keep working.)
	names := []string{"host"}
	for name := range req.Header {
		if ln := strings.ToLower(name); strings.HasPrefix(ln, "x-amz-") {
			names = append(names, ln)
		}
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		v := req.URL.Host
		if n != "host" {
			v = strings.TrimSpace(req.Header.Get(n))
		}
		ch.WriteString(n + ":" + v + "\n")
	}
	signedHeaders := strings.Join(names, ";")
	canonicalHeaders := ch.String()

	canonicalRequest := strings.Join([]string{
		req.Method, canonicalURI, canonicalQuery,
		canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/s3/aws4_request", datestamp, region)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%s",
		amzdate, scope, sha256hex([]byte(canonicalRequest)))

	sigKey := getCachedDerivedKey(secretKey, datestamp, region, "s3")
	signature := hex.EncodeToString(hmacSHA256(sigKey, []byte(stringToSign)))

	auth := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, scope, signedHeaders, signature)
	req.Header.Set("Authorization", auth)
}

// canonicalQueryString encodes a query the SigV4 way: every key and value
// strictly URI-encoded, and the pairs sorted.
func canonicalQueryString(v url.Values) string {
	parts := make([]string, 0, len(v))
	for k, vals := range v {
		for _, val := range vals {
			parts = append(parts, uriEncode(k)+"="+uriEncode(val))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "&")
}

func sha256hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// uriEncodePath strictly URI-encodes each path segment (preserving '/') per the
// AWS SigV4 canonical-URI rules, so signatures match the server for keys with
// '&', '$', spaces, etc. For keys without special characters it is a no-op.
func uriEncodePath(p string) string {
	segs := strings.Split(p, "/")
	for i, seg := range segs {
		segs[i] = uriEncode(seg)
	}
	return strings.Join(segs, "/")
}

// uriEncode strictly URI-encodes s, leaving only the unreserved characters.
func uriEncode(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func deriveKey(secret, datestamp, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), []byte(datestamp))
	k = hmacSHA256(k, []byte(region))
	k = hmacSHA256(k, []byte(service))
	k = hmacSHA256(k, []byte("aws4_request"))
	return k
}

func extractXMLValues(xml, tag string) []string {
	var values []string
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	for {
		start := strings.Index(xml, openTag)
		if start == -1 {
			break
		}
		start += len(openTag)
		end := strings.Index(xml[start:], closeTag)
		if end == -1 {
			break
		}
		values = append(values, xml[start:start+end])
		xml = xml[start+end+len(closeTag):]
	}
	return values
}

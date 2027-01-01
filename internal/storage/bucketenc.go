package storage

import (
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"github.com/klauspost/compress/zstd"
	"io"
	"sync"

	"github.com/Kodiqa-Solutions/VaultS3/internal/bucketcrypto"
)

// PerBucketEngine encrypts/decrypts objects with a per-bucket data key resolved
// from a bucketcrypto.Manager (see docs/design/per-bucket-encryption.md, phase 3).
// Buckets without a key are stored as plaintext (opt-out). Objects written before
// per-bucket mode — which lack the per-bucket header — are read with an optional
// legacy global key, or as plaintext when none is configured.
//
// All non-crypto Engine methods delegate to the embedded inner Engine.
type PerBucketEngine struct {
	Engine              // inner engine; promoted methods delegate by default
	mu     sync.RWMutex // guards mgr (set after construction, before serving)
	mgr    *bucketcrypto.Manager
	legacy cipher.AEAD // optional: decrypt legacy global-key objects
	// legacyKey is the same key as legacy, kept in raw form because the streaming
	// format derives a per-chunk AEAD rather than reusing one.
	legacyKey []byte
	// whole shares the plaintext of VS3X and legacy global-key objects between
	// concurrent readers, since those formats decrypt in one piece.
	whole wholeFlight
}

// NewPerBucketEngine wraps inner. legacyKey (32 bytes) is optional and only used
// to read objects written by the old server-wide encryption.
func NewPerBucketEngine(inner Engine, legacyKey []byte) (*PerBucketEngine, error) {
	pe := &PerBucketEngine{Engine: inner}
	if len(legacyKey) > 0 {
		if len(legacyKey) != 32 {
			return nil, fmt.Errorf("legacy key must be 32 bytes, got %d", len(legacyKey))
		}
		block, err := aes.NewCipher(legacyKey)
		if err != nil {
			return nil, err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		pe.legacy = gcm
		pe.legacyKey = append([]byte(nil), legacyKey...)
	}
	return pe, nil
}

// SetManager wires the per-bucket key manager. Until set, every bucket is treated
// as opted-out (plaintext).
func (e *PerBucketEngine) SetManager(m *bucketcrypto.Manager) {
	e.mu.Lock()
	e.mgr = m
	e.mu.Unlock()
}

func (e *PerBucketEngine) manager() *bucketcrypto.Manager {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.mgr
}

// seal encrypts plaintext for a bucket (or returns it unchanged when the bucket
// is opted out / no manager is set).
func (e *PerBucketEngine) seal(bucket string, plaintext []byte) ([]byte, error) {
	m := e.manager()
	if m == nil {
		return plaintext, nil
	}
	out, _, err := m.Encrypt(bucket, plaintext)
	return out, err
}

// open reverses seal, picking the scheme from the blob: per-bucket header → the
// bucket's key; else the legacy global key (if configured); else plaintext.
func (e *PerBucketEngine) open(bucket string, data []byte) ([]byte, error) {
	if m := e.manager(); m != nil && bucketcrypto.HasHeader(data) {
		return m.Decrypt(bucket, data)
	}
	if e.legacy != nil {
		ns := e.legacy.NonceSize()
		if len(data) >= ns {
			if plain, err := e.legacy.Open(nil, data[:ns], data[ns:], nil); err == nil {
				return plain, nil
			}
		}
		// Not sealed with the legacy key. A headerless blob is either a legacy
		// global-key object or the plaintext of a bucket that never opted in, and
		// nothing on disk distinguishes them, so the only way to tell is to try.
		// Failing outright here made every plaintext object in an opted-out bucket
		// unreadable the moment a legacy_key was configured: the write returned
		// 200 and the read returned 404, which told the client an object it had
		// just stored did not exist. The zero-byte case was already special-cased
		// in get() for exactly this reason; this is the rest of it.
		//
		// Serving the bytes untouched is safe to get wrong in only one direction:
		// if this really were a corrupt legacy blob, the client compares it with
		// the ETag and rejects it, rather than silently accepting bad data.
	}
	return data, nil
}

// maxWholeObjectStored bounds the blobs that still take the whole-object read
// path (VS3X and legacy global-key objects): the plaintext limit plus room for
// the largest header, nonce and tag any of those formats carries. Plaintext
// objects never pass through here and have no such limit.
const maxWholeObjectStored = maxEncryptedSize + 64

// readWhole reads a whole-object blob into memory so it can be authenticated.
// A blob larger than the format allows is refused outright: the previous
// LimitReader silently cut such objects short and handed the client an
// incomplete file with a 200 (issue #53).
func (e *PerBucketEngine) readWhole(r ReadSeekCloser, stored int64) ([]byte, error) {
	defer r.Close()
	if stored < 0 || stored > maxWholeObjectStored {
		return nil, fmt.Errorf("storage: encrypted object too large (%d bytes)", stored)
	}
	buf := make([]byte, stored)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// peekPerBucketHeader reports whether the blob starts with the VS3X whole-object
// header, leaving the reader positioned at the start.
func peekPerBucketHeader(r io.ReadSeeker) (bool, error) {
	var magic [4]byte
	n, _ := io.ReadFull(r, magic[:])
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return bucketcrypto.HasHeader(magic[:n]), nil
}

// put writes reader through the bucket's key, streaming when the bucket is
// encrypted and delegating untouched when it is opted out.
// ErrBucketKeyUnavailable means the bucket is configured to encrypt but this
// node cannot see its key yet, so the write must not proceed. It is transient:
// the key arrives with the next Raft entry, and the S3 layer turns it into a
// 503 so the client's own retry succeeds.
var ErrBucketKeyUnavailable = errors.New("bucket encryption key has not reached this node yet")

func (e *PerBucketEngine) put(bucket string, reader io.Reader, size int64,
	inner func(io.Reader, int64) (int64, string, error),
) (int64, string, error) {
	m := e.manager()
	if m == nil {
		return inner(reader, size)
	}
	dek, version, ok, err := m.CurrentKey(bucket)
	if err != nil {
		return 0, "", fmt.Errorf("bucket key: %w", err)
	}
	if !ok {
		// There is no key. Either the bucket opted out, which means plaintext by
		// choice, or this node has the bucket's encryption config but not yet its
		// key and is simply behind. Those two look identical here and must not be
		// treated the same: taking the plaintext branch in the second case writes
		// an object in the clear into a bucket that asked for encryption, and
		// nothing ever goes back to fix it.
		if m.EncryptionPending(bucket) {
			return 0, "", ErrBucketKeyUnavailable
		}
		// Opted out: stored as plaintext, exactly as before.
		return inner(reader, size)
	}
	return sealStreamToEngine(dek, uint32(version), reader, size, inner)
}

// streamKey resolves which key sealed a VS3S blob from its key version.
//
// Per-bucket DEK versions start at 1, so version 0 means the object was sealed
// with a server-wide key: either written by this server before per-bucket mode
// was turned on, or by a plain encrypting engine. Those read with the legacy
// key, which is the streaming-format counterpart of the same rule open() applies
// to whole-object blobs.
func (e *PerBucketEngine) streamKey(bucket string, keyVersion uint32) ([]byte, error) {
	if keyVersion == 0 {
		if e.legacyKey == nil {
			return nil, fmt.Errorf("decrypt: object was sealed with a server-wide key but none is configured (set encryption.legacy_key)")
		}
		return e.legacyKey, nil
	}
	m := e.manager()
	if m == nil {
		return nil, fmt.Errorf("decrypt: object is encrypted but no key manager is configured")
	}
	dek, err := m.KeyForVersion(bucket, int(keyVersion))
	if err != nil {
		return nil, fmt.Errorf("bucket key v%d: %w", keyVersion, err)
	}
	return dek, nil
}

// get resolves the format from the stored blob: VS3S streams with the key
// version named in its header (or passes through when that version says the
// key is the customer's), VS3X and legacy global-key blobs take the
// whole-object path they were written with, and plaintext passes through.
// flightKey names the stored blob so concurrent whole-object reads of it share
// one plaintext (see wholeflight.go).
func (e *PerBucketEngine) get(bucket, key, flightKey string, reader ReadSeekCloser, stored int64) (ReadSeekCloser, int64, error) {
	// An empty object carries no header and no ciphertext, so there is nothing to
	// decrypt. Without this it fell through to the whole-object path, which
	// rejected it as "encrypted data too short", making every zero-byte object in
	// a bucket that had not opted in unreadable once a legacy key was configured.
	if stored == 0 {
		return reader, 0, nil
	}
	reader, stored, uerr := e.unwrapLegacyCompression(key, reader, stored)
	if uerr != nil {
		return nil, 0, uerr
	}
	if h, ok := peekStreamHeader(reader); ok {
		if h.keyVersion == CustomerKeyVersion {
			// An SSE-C object in an opted-out bucket: sealed by the handler with the
			// customer's key, which this engine never sees. It must not be mistaken
			// for a version-0 server-wide blob and fed to the legacy key.
			return passThroughCustomerBlob(reader, stored)
		}
		dek, err := e.streamKey(bucket, h.keyVersion)
		if err != nil {
			reader.Close()
			return nil, 0, err
		}
		sr, err := newStreamReader(reader, stored, h, dek)
		if err != nil {
			reader.Close()
			return nil, 0, fmt.Errorf("open encrypted stream: %w", err)
		}
		return sr, sr.Size(), nil
	}

	// Only two formats remain: a VS3X whole-object blob, or a headerless blob
	// that is legacy global-key ciphertext when a legacy key is configured and
	// plaintext otherwise. Plaintext needs no work, so it is handed back as the
	// underlying reader: seekable, streamed, and never held in memory. Before
	// this, every object in an opted-out bucket was read whole on every GET,
	// which turned a 1 KB range read of a large object into a full copy of it
	// and truncated anything past 1 GiB (issue #53).
	perBucket, err := peekPerBucketHeader(reader)
	if err != nil {
		reader.Close()
		return nil, 0, fmt.Errorf("read object: %w", err)
	}
	if !(perBucket && e.manager() != nil) && e.legacy == nil {
		return reader, stored, nil
	}
	return e.whole.open(flightKey, reader, func() ([]byte, error) {
		data, err := e.readWhole(reader, stored)
		if err != nil {
			return nil, fmt.Errorf("read object: %w", err)
		}
		plain, err := e.open(bucket, data)
		if err != nil {
			return nil, fmt.Errorf("decrypt: %w", err)
		}
		return plain, nil
	})
}

func (e *PerBucketEngine) PutObject(bucket, key string, reader io.Reader, size int64) (int64, string, error) {
	if IsDirMarker(key) {
		return e.Engine.PutObject(bucket, key, reader, size)
	}
	return e.put(bucket, reader, size, func(body io.Reader, storedSize int64) (int64, string, error) {
		return e.Engine.PutObject(bucket, key, body, storedSize)
	})
}

func (e *PerBucketEngine) GetObject(bucket, key string) (ReadSeekCloser, int64, error) {
	if IsDirMarker(key) {
		return e.Engine.GetObject(bucket, key)
	}
	reader, stored, err := e.Engine.GetObject(bucket, key)
	if err != nil {
		return nil, 0, err
	}
	return e.get(bucket, key, wholeFlightKey(bucket, key, "", stored), reader, stored)
}

func (e *PerBucketEngine) PutObjectVersion(bucket, key, versionID string, reader io.Reader, size int64) (int64, string, error) {
	return e.put(bucket, reader, size, func(body io.Reader, storedSize int64) (int64, string, error) {
		return e.Engine.PutObjectVersion(bucket, key, versionID, body, storedSize)
	})
}

func (e *PerBucketEngine) GetObjectVersion(bucket, key, versionID string) (ReadSeekCloser, int64, error) {
	reader, stored, err := e.Engine.GetObjectVersion(bucket, key, versionID)
	if err != nil {
		return nil, 0, err
	}
	return e.get(bucket, key, wholeFlightKey(bucket, key, versionID, stored), reader, stored)
}

// unwrapLegacyCompression undoes the compression that wrapped encryption before
// 4.4.70 (see openSealed), and only that.
//
// This engine is the one encryption layer that also stores plaintext: a bucket
// that has not opted in keeps the caller's bytes as they are. It used to unwrap
// any blob that began with a zstd or gzip magic, so a user's own .gz or .zst
// file in such a bucket came back decompressed: a different body, a different
// length, and a checksum the client rejects. Three rules now decide:
//
//   - A key the compressor has always passed through (.gz, .zst, .zip, ...) was
//     never compressed by VaultS3, so it is never unwrapped.
//   - A blob that does not decompress cleanly is the caller's own bytes.
//   - A blob that does decompress is kept decompressed only when what is inside
//     is sealed, or when the legacy server-wide key actually opens it.
//     Otherwise it is returned as stored, and the compression layer above,
//     when there is one, removes its own wrapping.
//
// What was compressed was ciphertext, which does not compress, so a legacy
// blob decompresses to about its stored size. The check decodes no further
// than that: a user's file that decompresses to more is not legacy. It used
// to be decoded in full on every GET (a 32 KB zstd file to 1 GB, with no
// content size in its header), and with a legacy key configured any such
// file was served decompressed, other bytes than were stored.
func (e *PerBucketEngine) unwrapLegacyCompression(key string, reader ReadSeekCloser, stored int64) (ReadSeekCloser, int64, error) {
	if neverCompressed(key) || !hasCompressionMagic(reader) {
		return reader, stored, nil
	}
	if !e.isLegacyWrapped(reader, stored) {
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			_ = reader.Close()
			return nil, 0, err
		}
		return reader, stored, nil
	}
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		_ = reader.Close()
		return nil, 0, err
	}
	dr, size, err := decompressIfCompressed(keepOpen{reader}, stored)
	if err != nil {
		if _, serr := reader.Seek(0, io.SeekStart); serr != nil {
			reader.Close()
			return nil, 0, serr
		}
		return reader, stored, nil
	}
	var magic [4]byte
	n, _ := io.ReadFull(dr, magic[:])
	inner := magic[:n]
	if string(inner) == streamMagic || bucketcrypto.HasHeader(inner) || e.legacy != nil {
		if _, err := dr.Seek(0, io.SeekStart); err != nil {
			dr.Close()
			reader.Close()
			return nil, 0, err
		}
		return closeBoth{ReadSeekCloser: dr, under: reader}, size, nil
	}
	dr.Close()
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		reader.Close()
		return nil, 0, err
	}
	return reader, stored, nil
}

// hasCompressionMagic peeks for a zstd or gzip magic and rewinds.
func hasCompressionMagic(r ReadSeekCloser) bool {
	var m [4]byte
	n, _ := io.ReadFull(r, m[:])
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return false
	}
	isZstd := n == 4 && m[0] == 0x28 && m[1] == 0xB5 && m[2] == 0x2F && m[3] == 0xFD
	isGzip := n >= 2 && m[0] == 0x1F && m[1] == 0x8B
	return isZstd || isGzip
}

// keepOpen hides Close, so a decoder that gives up does not close the stored
// blob it was handed, which is still needed to serve the bytes as they are.
type keepOpen struct{ ReadSeekCloser }

func (keepOpen) Close() error { return nil }

// closeBoth is a decoded reader that also closes the stored blob under it.
type closeBoth struct {
	ReadSeekCloser
	under io.Closer
}

func (c closeBoth) Close() error {
	err := c.ReadSeekCloser.Close()
	if uerr := c.under.Close(); err == nil {
		err = uerr
	}
	return err
}

// isLegacyWrapped reports whether a stored blob with a compression magic is
// the pre-4.4.70 compression of sealed data: it decompresses to no more than
// about its stored size, and what is inside carries a seal header or opens
// with the legacy key. It reads the blob once, decoding at most that much.
func (e *PerBucketEngine) isLegacyWrapped(reader ReadSeekCloser, stored int64) bool {
	limit := stored + stored/8 + 64<<10
	var dec io.Reader
	var m [4]byte
	n, _ := io.ReadFull(reader, m[:])
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return false
	}
	switch {
	case n == 4 && m[0] == 0x28 && m[1] == 0xB5 && m[2] == 0x2F && m[3] == 0xFD:
		d, err := zstd.NewReader(reader, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return false
		}
		defer d.Close()
		dec = d
	case n >= 2 && m[0] == 0x1F && m[1] == 0x8B:
		g, err := gzip.NewReader(reader)
		if err != nil {
			return false
		}
		defer func() { _ = g.Close() }()
		dec = g
	default:
		return false
	}
	head := make([]byte, 4)
	hn, _ := io.ReadFull(dec, head)
	head = head[:hn]
	sealed := string(head) == streamMagic || bucketcrypto.HasHeader(head)
	if sealed {
		rest, err := io.Copy(io.Discard, io.LimitReader(dec, limit))
		return err == nil && int64(hn)+rest <= limit
	}
	if e.legacy == nil || stored > maxWholeObjectStored {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(dec, limit))
	if err != nil || int64(hn+len(body)) > limit {
		return false
	}
	data := append(head, body...)
	ns := e.legacy.NonceSize()
	if len(data) < ns {
		return false
	}
	_, err = e.legacy.Open(nil, data[:ns], data[ns:], nil)
	return err == nil
}

// ObjectSealed reports whether one stored object is encrypted at rest, read
// from the stored blob itself rather than from the bucket's configuration.
// known is false when the bytes cannot settle it, and the caller then keeps
// whatever it would have said before.
//
// The bucket's setting is not the object's state. An object written while the
// bucket had no encryption stays plaintext after encryption is turned on
// again, and answering from the bucket told clients such an object was
// encrypted. A false claim of encryption is worse than none, because it is the
// answer a compliance check reads.
//
// The blob speaks for itself in every format new writes use: a VS3S or VS3X
// header means sealed, either one under an outer compression from before
// 4.4.70 too, and without a legacy key anything else is stored as it came. A
// headerless blob with a legacy key configured may be legacy ciphertext, so
// that case, and any blob this node cannot open (an erasure coded object,
// whose shards sit under other names, or data that lives on another node), is
// left unknown.
//
// versionID "null" falls back to the object path, as the read path does for an
// object stored before its bucket was versioned.
func (e *PerBucketEngine) ObjectSealed(bucket, key, versionID string) (sealed, known bool) {
	if IsDirMarker(key) {
		return false, false
	}
	var (
		r      ReadSeekCloser
		stored int64
		err    error
	)
	if versionID == "" {
		r, stored, err = e.Engine.GetObject(bucket, key)
	} else {
		r, stored, err = e.Engine.GetObjectVersion(bucket, key, versionID)
		if err != nil && versionID == "null" {
			r, stored, err = e.Engine.GetObject(bucket, key)
		}
	}
	if err != nil {
		return false, false
	}
	defer r.Close()
	// get() serves an empty blob as it is, so an empty object is plaintext.
	if stored == 0 {
		return false, true
	}
	if isSealedHead(r) {
		return true, true
	}
	if !neverCompressed(key) && hasCompressionMagic(r) && compressedHeadSealed(r) {
		return true, true
	}
	if e.legacy != nil {
		return false, false
	}
	return false, true
}

// isSealedHead reports whether r starts with a VS3S or VS3X header, and
// rewinds.
func isSealedHead(r ReadSeekCloser) bool {
	var m [4]byte
	n, _ := io.ReadFull(r, m[:])
	_, _ = r.Seek(0, io.SeekStart)
	head := m[:n]
	return string(head) == streamMagic || bucketcrypto.HasHeader(head)
}

// compressedHeadSealed decodes only the first bytes of a zstd or gzip blob and
// reports whether they are a VS3S or VS3X header, the layering writes used
// before 4.4.70. A blob the compressor wrote over plaintext decodes to the
// caller's own bytes and answers false.
func compressedHeadSealed(r ReadSeekCloser) bool {
	var m [4]byte
	n, _ := io.ReadFull(r, m[:])
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return false
	}
	var dec io.Reader
	switch {
	case n == 4 && m[0] == 0x28 && m[1] == 0xB5 && m[2] == 0x2F && m[3] == 0xFD:
		d, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return false
		}
		defer d.Close()
		dec = d
	case n >= 2 && m[0] == 0x1F && m[1] == 0x8B:
		g, err := gzip.NewReader(r)
		if err != nil {
			return false
		}
		defer func() { _ = g.Close() }()
		dec = g
	default:
		return false
	}
	head := make([]byte, 4)
	hn, _ := io.ReadFull(dec, head)
	head = head[:hn]
	return string(head) == streamMagic || bucketcrypto.HasHeader(head)
}

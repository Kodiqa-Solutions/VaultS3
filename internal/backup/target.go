package backup

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Kodiqa-Solutions/VaultS3/internal/config"
	"github.com/Kodiqa-Solutions/VaultS3/internal/durable"
)

type Target interface {
	Write(bucket, key string, reader io.Reader, size int64, modified int64) error
	// Has reports whether the target holds the object as last modified then.
	Has(bucket, key string, size, modified int64) bool
	// WriteMetadata stores a copy of the metadata database, produced by fn.
	WriteMetadata(fn func(io.Writer) error) error
	Close() error
}

func NewTarget(cfg config.BackupTarget) (Target, error) {
	switch cfg.Type {
	case "local", "":
		return NewLocalTarget(cfg.Path)
	default:
		return nil, fmt.Errorf("unsupported backup target type: %s", cfg.Type)
	}
}

// metadataDir holds the metadata copy inside a target. Bucket names cannot
// contain an underscore, so it can never collide with a bucket's directory.
const metadataDir = "_vaults3"

// MetadataFile is where a local target keeps the metadata copy: a bbolt
// database that can replace metadata.db on restore.
const MetadataFile = "metadata.db"

// Backup files hold every object's plaintext and the whole metadata database,
// credentials included, so they are readable by the server's user only.
const (
	backupFileMode = 0o600
	backupDirMode  = 0o700
)

type LocalTarget struct {
	basePath string
}

func NewLocalTarget(basePath string) (*LocalTarget, error) {
	if err := durable.MkdirAll(basePath, backupDirMode); err != nil {
		return nil, fmt.Errorf("create backup dir: %w", err)
	}
	// Made once per backup. Older backups may have been moved away since the
	// last one, and their folders with them.
	if abs, err := filepath.Abs(basePath); err == nil {
		durable.Forget(abs)
	}
	durable.Forget(basePath)
	return &LocalTarget{basePath: basePath}, nil
}

// objectSuffix names the file of an object whose key is also a folder of others
// ("a" beside "a/b", or with versioning beside "a/"): it cannot be at that path.
const objectSuffix = ".vaults3-object"

// Has compares size and time, which Write gives the file. Comparing only with
// the time of the last backup missed every object that arrived with an older
// date, by a migration or the restore of a snapshot.
func (t *LocalTarget) Has(bucket, key string, size, modified int64) bool {
	p := filepath.Join(t.basePath, bucket, key)
	if strings.HasSuffix(key, "/") {
		fi, err := os.Stat(p)
		return err == nil && fi.IsDir()
	}
	fi, err := os.Stat(p)
	if err == nil && fi.IsDir() {
		fi, err = os.Stat(p + objectSuffix)
	}
	return err == nil && fi.Mode().IsRegular() && fi.Size() == size && fi.ModTime().Unix() == modified
}

// makeWay turns a file that stands where a folder is needed into
// <name>.vaults3-object, the place Write gives such an object.
func makeWay(base, dir string) error {
	for p := dir; len(p) > len(base); p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err == nil && fi.Mode().IsRegular() {
			return os.Rename(p, p+objectSuffix)
		}
		if err == nil {
			return nil
		}
	}
	return nil
}

func (t *LocalTarget) Write(bucket, key string, reader io.Reader, size int64, modified int64) error {
	p := filepath.Join(t.basePath, bucket, key)
	// Validate the resolved path stays within basePath to prevent traversal
	absBase, err := filepath.Abs(t.basePath)
	if err != nil {
		return fmt.Errorf("resolve base path: %w", err)
	}
	absPath, err := filepath.Abs(p)
	if err != nil {
		return fmt.Errorf("resolve target path: %w", err)
	}
	if !strings.HasPrefix(absPath, absBase+string(filepath.Separator)) {
		return fmt.Errorf("path traversal detected")
	}
	if strings.HasSuffix(key, "/") {
		// A folder marker is a folder. As a file it stood in the way of every
		// object in it, and the whole backup failed there each time.
		if err := makeWay(absBase, absPath); err != nil {
			return err
		}
		if err := os.MkdirAll(absPath, backupDirMode); err != nil {
			return err
		}
		if size == 0 {
			return durable.EnsureDir(absBase, absPath)
		}
		absPath += objectSuffix
	} else if err := makeWay(absBase, filepath.Dir(absPath)); err != nil {
		return err
	} else if fi, err := os.Lstat(absPath); err == nil && fi.IsDir() {
		absPath += objectSuffix
	}
	if err := writeFileAtomic(absBase, absPath, func(w io.Writer) error {
		_, err := io.Copy(w, reader)
		return err
	}); err != nil {
		return err
	}
	if modified <= 0 {
		return nil
	}
	at := time.Unix(modified, 0)
	return os.Chtimes(absPath, at, at)
}

func (t *LocalTarget) WriteMetadata(fn func(io.Writer) error) error {
	return writeFileAtomic(t.basePath, filepath.Join(t.basePath, metadataDir, MetadataFile), fn)
}

// writeFileAtomic writes through a temp file and renames it into place, so a
// backup that fails part way leaves the previous copy of the file whole rather
// than truncated.
func writeFileAtomic(base, dst string, fn func(io.Writer) error) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, backupDirMode); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".vaults3-backup-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(backupFileMode); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := fn(f); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := durable.SyncDir(dir); err != nil {
		return err
	}
	return durable.EnsureDir(base, dir)
}

func (t *LocalTarget) Close() error {
	return nil
}

package storage

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// KeyFolding reports how the filesystem holding dir folds file names, or ""
// when it keeps every spelling apart. The engine stores an object at its key,
// so on a volume that ignores letter case (macOS APFS and Windows NTFS by
// default, Docker Desktop bind mounts of either) "Doc.txt" and "doc.txt" are
// one file, and on one that ignores Unicode normalization (APFS) so are
// "caf\u00e9" and "cafe\u0301". A write of one key then replaces the data of
// the other, past that object's lock and past a policy that grants only one
// of the two spellings. Nothing on disk can tell the two keys apart again, so
// the server cannot fix this itself: KeyFolding lets it say so at startup.
func KeyFolding(dir string) (string, error) {
	// The probes use the prefix of the engine's own temporary files, which no
	// key may contain, so they can never meet an object.
	f, err := os.CreateTemp(dir, ".vaults3-tmp-fold-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	_ = f.Close()
	defer os.Remove(name)

	var folds []string
	if sameFile(name, filepath.Join(filepath.Dir(name), strings.ToUpper(filepath.Base(name)))) {
		folds = append(folds, "letter case")
	}
	nfc := name + "-\u00e9"
	g, err := os.OpenFile(nfc, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		_ = g.Close()
		defer os.Remove(nfc)
		if sameFile(nfc, name+"-e\u0301") {
			folds = append(folds, "Unicode normalization")
		}
	}
	return strings.Join(folds, " and "), nil
}

func sameFile(a, b string) bool {
	fa, err := os.Lstat(a)
	if err != nil {
		return false
	}
	fb, err := os.Lstat(b)
	return err == nil && os.SameFile(fa, fb)
}

// WarnIfKeysFold logs a warning when the filesystem holding dir folds file
// names (see KeyFolding). It only warns: refusing to start would stop every
// server already running on such a volume, where keys that differ only in
// case are often never used.
func WarnIfKeysFold(what, dir string) {
	folds, err := KeyFolding(dir)
	if err != nil {
		slog.Warn("could not check whether the filesystem keeps object keys apart", "dir", what, "path", dir, "error", err)
		return
	}
	if folds != "" {
		slog.Warn("this filesystem ignores "+folds+" in file names: object keys that differ only in "+folds+
			" share one file, so writing one replaces the other's data, even when that object is locked. Use a case-sensitive volume (Linux ext4 or xfs, a case-sensitive APFS volume) for data you keep",
			"dir", what, "path", dir)
	}
}

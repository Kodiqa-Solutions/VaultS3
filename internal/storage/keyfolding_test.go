package storage

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// folds says, independently of KeyFolding, whether dir's filesystem gives two
// spellings one file.
func folds(t *testing.T, dir, a, b string) bool {
	t.Helper()
	p := filepath.Join(dir, a)
	if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(p)
	_, err := os.Stat(filepath.Join(dir, b))
	return err == nil
}

// Regression (5.0.24 full review): on a volume that ignores letter case or
// Unicode normalization (macOS APFS, Windows, Docker Desktop bind mounts),
// "Locked/doc.txt" and "locked/DOC.TXT" are one file, so a write of one key
// replaced the other's data, past its lock. Nothing detected or reported it.
// KeyFolding must report exactly what the volume does, and the server warns
// at startup. On Linux CI the volume keeps both apart and the answer is "".
func TestKeyFoldingReportsWhatTheVolumeDoes(t *testing.T) {
	dir := t.TempDir()
	wantCase := folds(t, dir, "probe-aB", "probe-Ab")
	wantNorm := folds(t, dir, "probe-\u00e9", "probe-e\u0301")
	got, err := KeyFolding(dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "letter case") != wantCase {
		t.Errorf("KeyFolding = %q, the volume folds letter case: %v", got, wantCase)
	}
	if strings.Contains(got, "Unicode normalization") != wantNorm {
		t.Errorf("KeyFolding = %q, the volume folds Unicode normalization: %v", got, wantNorm)
	}
	t.Logf("this volume: folds case %v, normalization %v", wantCase, wantNorm)

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	WarnIfKeysFold("data_dir", dir)
	slog.SetDefault(prev)
	if warned := strings.Contains(buf.String(), "share one file"); warned != (wantCase || wantNorm) {
		t.Errorf("warned %v on a volume that folds case %v, normalization %v: %s", warned, wantCase, wantNorm, buf.String())
	}
	// The probes leave nothing behind.
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the probe left %d files", len(entries))
	}
}

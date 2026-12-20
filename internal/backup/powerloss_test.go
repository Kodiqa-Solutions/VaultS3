package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/durable/crashtest"
)

// A finished backup survives a power loss, also when the folder of the one
// before was moved away in between, as log rotation does.
func TestBackupSurvivesAPowerLoss(t *testing.T) {
	disk := crashtest.Watch(t)
	base := t.TempDir()
	dir := filepath.Join(base, "backup")
	for run := 1; run <= 2; run++ {
		target, err := NewLocalTarget(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := target.Write("b", "x/y/k", strings.NewReader("data"), 4, 0); err != nil {
			t.Fatal(err)
		}
		if lost := disk.Lost(base, filepath.Join(dir, "b", "x", "y", "k")); lost != "" {
			t.Fatalf("run %d: a power loss drops %s", run, lost)
		}
		if err := os.Rename(dir, filepath.Join(base, "old"+string(rune(48+run)))); err != nil {
			t.Fatal(err)
		}
	}
}

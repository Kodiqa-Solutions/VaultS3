package metadata

import (
	"path/filepath"
	"testing"

	"github.com/Kodiqa-Solutions/VaultS3/internal/durable/crashtest"
)

// Regression (issue #66): a power loss dropped the database file of a new
// installation, and the next start made an empty one.
func TestNewDatabaseSurvivesAPowerLoss(t *testing.T) {
	disk := crashtest.Watch(t)
	base := t.TempDir()
	path := filepath.Join(base, "vaults3.db")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if lost := disk.Lost(base, path); lost != "" {
		t.Fatalf("a power loss drops %s", lost)
	}
}

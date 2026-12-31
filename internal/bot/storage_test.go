package bot

import (
	"path/filepath"
	"testing"

	"ok-gobot/internal/storage"
)

func newBotTestStore(t *testing.T) *storage.Store {
	t.Helper()

	// Keep the file-backed WAL and connection pool. These fixtures test bot
	// behavior, so schema setup and writes can skip crash-durability syncs.
	const options = "?_busy_timeout=30000&_synchronous=OFF"
	store, err := storage.New(filepath.Join(t.TempDir(), "bot.db") + options)
	if err != nil {
		t.Fatalf("open bot test store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close bot test store: %v", err)
		}
	})
	return store
}

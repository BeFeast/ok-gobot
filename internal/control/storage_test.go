package control

import (
	"path/filepath"
	"testing"

	"ok-gobot/internal/storage"
)

func newControlTestStore(t *testing.T) *storage.Store {
	t.Helper()

	store, err := storage.New(filepath.Join(t.TempDir(), "control.db") + "?_synchronous=OFF")
	if err != nil {
		t.Fatalf("open control test store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close control test store: %v", err)
		}
	})
	return store
}

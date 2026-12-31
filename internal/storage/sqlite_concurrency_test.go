package storage

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSQLiteConcurrentReadModifyWrite(t *testing.T) {
	store, err := New(filepath.Join(t.TempDir(), "concurrent.db") + storageTestDSNOptions)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.DB()
	if _, err := db.Exec("CREATE TABLE counter (value INTEGER NOT NULL); INSERT INTO counter VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", mode, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const writers, rounds = 12, 20
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, writers)
	for range writers {
		wg.Go(func() {
			<-start
			for range rounds {
				if err := incrementInTransaction(ctx, db); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	var count int
	if err := db.QueryRow("SELECT value FROM counter").Scan(&count); err != nil || count != writers*rounds {
		t.Fatalf("counter = %d, %v; want %d committed increments", count, err, writers*rounds)
	}
}

func incrementInTransaction(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin writer: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	var value int
	if err := tx.QueryRowContext(ctx, "SELECT value FROM counter").Scan(&value); err != nil {
		return fmt.Errorf("read counter: %w", err)
	}
	// Give other writers a chance to acquire a read snapshot if BEGIN is deferred.
	time.Sleep(time.Millisecond)
	if _, err := tx.ExecContext(ctx, "UPDATE counter SET value = ?", value+1); err != nil {
		return fmt.Errorf("update counter: %w", err)
	}
	return tx.Commit()
}

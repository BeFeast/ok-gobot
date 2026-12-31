package cli

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"ok-gobot/internal/config"
	"ok-gobot/internal/storage"
)

func TestDoctorStorageWithImmediateWriter(t *testing.T) {
	for _, journalMode := range []string{"DELETE", "WAL"} {
		t.Run(journalMode, func(t *testing.T) {
			cfg, writer := openDoctorTestDB(t)
			var mode string
			if err := writer.QueryRow("PRAGMA journal_mode=" + journalMode).Scan(&mode); err != nil {
				t.Fatal(err)
			}
			if !strings.EqualFold(mode, journalMode) {
				t.Fatalf("journal mode = %q, want %s", mode, journalMode)
			}
			if _, err := writer.Exec("CREATE TABLE example (value INTEGER)"); err != nil {
				t.Fatal(err)
			}

			ctx := context.Background()
			conn, err := writer.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			defer conn.ExecContext(ctx, "ROLLBACK")
			if _, err := conn.ExecContext(ctx, "INSERT INTO example VALUES (42)"); err != nil {
				t.Fatal(err)
			}

			if result := checkStorage(ctx, cfg); !result.passed {
				t.Fatalf("doctor failed with a write transaction open: %s", result.message)
			}

			// The writer has a zero busy timeout. A conflicting lock left by
			// doctor would make COMMIT fail immediately.
			if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
				t.Fatalf("commit after doctor: %v", err)
			}
		})
	}
}

func TestDoctorStorageMissingDatabaseWarns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "bot.db")
	result := checkStorage(context.Background(), &config.Config{StoragePath: path})
	if result.passed || !result.warning || !result.required {
		t.Fatalf("missing database: passed=%t warning=%t required=%t, want a required warning", result.passed, result.warning, result.required)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("doctor created the storage directory: stat error = %v", err)
	}
}

func TestDoctorStorageMissingDatabaseFailsWhenRequired(t *testing.T) {
	t.Setenv(requireStorageEnv, "1")
	path := filepath.Join(t.TempDir(), "bot.db")
	result := checkStorage(context.Background(), &config.Config{StoragePath: path})
	if result.passed || result.warning {
		t.Fatalf("missing database with %s=1: passed=%t warning=%t, want a failure", requireStorageEnv, result.passed, result.warning)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("doctor created the database: stat error = %v", err)
	}
}

func TestDoctorStorageMissingDatabaseUnderReadOnlyParentFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to any directory")
	}
	parent := filepath.Join(t.TempDir(), "locked")
	if err := os.Mkdir(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	result := checkStorage(context.Background(), &config.Config{StoragePath: filepath.Join(parent, "sub", "bot.db")})
	if result.passed || result.warning {
		t.Fatalf("uncreatable database: passed=%t warning=%t, want a failure", result.passed, result.warning)
	}
}

func TestSafeConfigErrorKeepsOnlyClassAndLine(t *testing.T) {
	var data map[string]interface{}
	err := yaml.Unmarshal([]byte("telegram:\n  token: example-credential\n bad: [\n"), &data)
	if err == nil {
		t.Fatal("expected a YAML error")
	}
	got := SafeConfigError(err)
	if !strings.Contains(got, "line ") || strings.Contains(got, "example-credential") {
		t.Fatalf("SafeConfigError(yaml) = %q, want a line number and no values", got)
	}
	err = fmt.Errorf("1 error(s) decoding:\n\n* cannot parse 'telegram.admin_id' as int: example-credential")
	if got := SafeConfigError(err); strings.Contains(got, "example-credential") || !strings.Contains(got, "wrong type") {
		t.Fatalf("SafeConfigError(decode) = %q", got)
	}
	err = fmt.Errorf("1 error(s) decoding:\n\n* 'contacts[line 123456789]' expected a map, got 'string'")
	if got := SafeConfigError(err); strings.Contains(got, "123456789") {
		t.Fatalf("SafeConfigError(decode with line-like key) = %q", got)
	}
	err = fmt.Errorf("While parsing config: yaml: unmarshal errors:\n  line 7: cannot unmarshal !!str `line 99:` into int")
	if got := SafeConfigError(err); !strings.Contains(got, "line 7 ") || strings.Contains(got, "99") {
		t.Fatalf("SafeConfigError(unmarshal) = %q", got)
	}
	if got := SafeConfigError(fmt.Errorf("open config: %w", os.ErrPermission)); got != "permission denied" {
		t.Fatalf("SafeConfigError(permission) = %q", got)
	}
}

func TestDoctorStorageAcceptsDSNStoragePath(t *testing.T) {
	cfg, db := openDoctorTestDB(t)
	if _, err := db.Exec("CREATE TABLE example (value INTEGER)"); err != nil {
		t.Fatal(err)
	}
	cfg.StoragePath = "file:" + cfg.StoragePath + "?_busy_timeout=5000"
	t.Setenv(requireStorageEnv, "1")
	if result := checkStorage(context.Background(), cfg); !result.passed {
		t.Fatalf("DSN storage path: %s", result.message)
	}
}

func TestSQLiteFilePath(t *testing.T) {
	for in, want := range map[string]string{
		"/srv/app/bot.db":                             "/srv/app/bot.db",
		"/srv/app/bot.db?_busy_timeout=5000":          "/srv/app/bot.db",
		"file:/srv/app/bot.db?mode=rwc":               "/srv/app/bot.db",
		"file:/srv/app/bot%20data.db?_busy_timeout=5": "/srv/app/bot data.db",
		"file:///srv/app/bot.db":                      "/srv/app/bot.db",
		"file://localhost/srv/app/bot.db#frag":        "/srv/app/bot.db",
		"file:bot.db":                                 "bot.db",
	} {
		if got := sqliteFilePath(in); got != want {
			t.Errorf("sqliteFilePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDoctorStorageDoesNotMigrateLegacySchema(t *testing.T) {
	cfg, db := openDoctorTestDB(t)
	if _, err := db.Exec("CREATE TABLE sessions (id INTEGER PRIMARY KEY, chat_id INTEGER UNIQUE, state TEXT, updated_at DATETIME)"); err != nil {
		t.Fatal(err)
	}
	var before, after int
	if err := db.QueryRow("PRAGMA schema_version").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if result := checkStorage(context.Background(), cfg); !result.passed {
		t.Fatalf("doctor rejected the legacy schema: %s", result.message)
	}
	if err := db.QueryRow("PRAGMA schema_version").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("doctor changed the schema version from %d to %d", before, after)
	}
}

func TestDoctorReadOnlyConnectionAllowsWALWriter(t *testing.T) {
	cfg, writer := openDoctorTestDB(t)
	var journalMode string
	if err := writer.QueryRow("PRAGMA journal_mode=WAL").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal mode = %q, want wal", journalMode)
	}
	if _, err := writer.Exec("CREATE TABLE example (value INTEGER)"); err != nil {
		t.Fatal(err)
	}
	reader, err := storage.OpenReadOnly(cfg.StoragePath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	snapshot, err := reader.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Rollback()
	var schemaVersion int
	if err := snapshot.QueryRow("PRAGMA schema_version").Scan(&schemaVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec("INSERT INTO example VALUES (42)"); err != nil {
		t.Fatalf("writer could not commit while the doctor reader held a snapshot: %v", err)
	}
}

func openDoctorTestDB(t *testing.T) (*config.Config, *sql.DB) {
	t.Helper()
	cfg := &config.Config{StoragePath: filepath.Join(t.TempDir(), "doctor.db")}
	db, err := sql.Open("sqlite3", cfg.StoragePath+"?_busy_timeout=0&_synchronous=OFF")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return cfg, db
}

func TestDoctorOmitsProviderResponseBody(t *testing.T) {
	const key = "example-credential"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, r.Header.Get("Authorization"))
	}))
	defer server.Close()

	cfg := &config.Config{}
	cfg.AI.Provider = "openai"
	cfg.AI.BaseURL = server.URL
	cfg.AI.APIKey = key
	result := checkProvider(cfg)[0]
	if result.passed || !strings.Contains(result.message, "HTTP 503") || strings.Contains(result.message, key) {
		t.Fatalf("unexpected provider diagnostic: %+v", result)
	}
}

package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// openStorePair opens two independent Store handles on the same database file,
// the way two engram processes do. The second handle fails at once on a held
// lock and write retries are off, so lock ordering is observable without timing.
func openStorePair(t *testing.T) (*Store, *Store) {
	t.Helper()
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()

	first, err := New(cfg)
	if err != nil {
		t.Fatalf("open first store: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := New(cfg)
	if err != nil {
		t.Fatalf("open second store: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	if _, err := second.DB().Exec("PRAGMA busy_timeout = 0"); err != nil {
		t.Fatalf("disable second store busy timeout: %v", err)
	}
	oldBackoffs := sqliteWriteRetryBackoffs
	sqliteWriteRetryBackoffs = nil
	t.Cleanup(func() { sqliteWriteRetryBackoffs = oldBackoffs })

	return first, second
}

// With a deferred BEGIN the second writer commits between the first writer's read
// and write, and the first writer fails with SQLITE_BUSY_SNAPSHOT.
func TestReadThenWriteTxAcrossStoresPersistsBothWrites(t *testing.T) {
	first, second := openStorePair(t)

	var secondErr error
	firstErr := first.withTx(func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&count); err != nil {
			return err
		}
		secondErr = second.CreateSession("second", "project", "/tmp/project")
		_, err := tx.Exec("INSERT INTO sessions (id, project, directory) VALUES ('first', 'project', '/tmp/project')")
		return err
	})
	if firstErr != nil {
		t.Fatalf("first store read-then-write: %v", firstErr)
	}
	if !isRetryableSQLiteLockError(secondErr) {
		t.Fatalf("second store wrote during the first store's transaction: err = %v", secondErr)
	}
	if err := second.CreateSession("second", "project", "/tmp/project"); err != nil {
		t.Fatalf("second store write after first commit: %v", err)
	}

	var persisted int
	if err := first.DB().QueryRow("SELECT COUNT(*) FROM sessions WHERE id IN ('first', 'second')").Scan(&persisted); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if persisted != 2 {
		t.Fatalf("persisted sessions = %d, want 2", persisted)
	}
}

func TestReadTxDoesNotBlockWriter(t *testing.T) {
	reader, writer := openStorePair(t)

	_, err := reader.withReadTx(func(tx *sql.Tx) ([]cloudUpgradeLegacyMutationEvaluation, error) {
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&count); err != nil {
			return nil, err
		}
		return nil, writer.CreateSession("writer", "project", "/tmp/project")
	})
	if err != nil {
		t.Fatalf("writer blocked by read-only transaction: %v", err)
	}
}

func TestStoreOpensDatabaseInDataDirWithSpecialCharacters(t *testing.T) {
	for name, dirName := range map[string]string{
		"space":         "data dir",
		"question mark": "data?dir",
		"hash":          "data#dir",
		"percent":       "data%dir",
		"percent hex":   "data%41dir",
		"all":           "a ?b#c%20d&e=f",
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			cfg := mustDefaultConfig(t)
			cfg.DataDir = filepath.Join(parent, dirName)

			s, err := New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := s.CreateSession("special", "project", "/tmp/project"); err != nil {
				t.Fatalf("create session: %v", err)
			}
			var seq int
			var schema, file string
			if err := s.DB().QueryRow("PRAGMA database_list").Scan(&seq, &schema, &file); err != nil {
				t.Fatalf("database_list: %v", err)
			}
			if err := s.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}

			want, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db"))
			if err != nil {
				t.Fatalf("stat database in data dir: %v", err)
			}
			got, err := os.Stat(file)
			if err != nil {
				t.Fatalf("stat opened database %q: %v", file, err)
			}
			if !os.SameFile(want, got) {
				t.Fatalf("opened %q, want the database in %q", file, cfg.DataDir)
			}
			entries, err := os.ReadDir(parent)
			if err != nil {
				t.Fatalf("read parent: %v", err)
			}
			if len(entries) != 1 {
				t.Fatalf("parent entries = %v, want only the data dir", entries)
			}

			reopened, err := newWithoutRepair(cfg)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer func() { _ = reopened.Close() }()
			if _, err := reopened.GetSession("special"); err != nil {
				t.Fatalf("read session after reopen: %v", err)
			}
		})
	}
}

// Another process can hold an exclusive lock while this one opens the database,
// for example during the checkpoint on last close.
func TestNewWaitsForLockHeldWhileOpening(t *testing.T) {
	cfg := mustDefaultConfig(t)
	cfg.DataDir = t.TempDir()

	holder, err := sql.Open("sqlite", filepath.Join(cfg.DataDir, "engram.db"))
	if err != nil {
		t.Fatalf("open holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	holder.SetMaxOpenConns(1)
	if _, err := holder.Exec("CREATE TABLE holder (id INTEGER); BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("take exclusive lock: %v", err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, err := holder.Exec("COMMIT")
		released <- err
	}()

	s, err := New(cfg)
	if releaseErr := <-released; releaseErr != nil {
		t.Fatalf("release exclusive lock: %v", releaseErr)
	}
	if err != nil {
		t.Fatalf("New while the database was locked: %v", err)
	}
	_ = s.Close()
}

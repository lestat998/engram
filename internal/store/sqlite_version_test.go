package store

import (
	"fmt"
	"slices"
	"testing"
)

// SQLite 3.51.3 fixes a WAL-reset bug that can corrupt the database.
func TestSQLiteVersionHasWALResetFix(t *testing.T) {
	s := newTestStore(t)

	var version string
	if err := s.DB().QueryRow("SELECT sqlite_version()").Scan(&version); err != nil {
		t.Fatalf("sqlite_version: %v", err)
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("parse sqlite_version %q: %v", version, err)
	}
	if slices.Compare([]int{major, minor, patch}, []int{3, 51, 3}) < 0 {
		t.Fatalf("sqlite_version = %s, want at least 3.51.3", version)
	}
}

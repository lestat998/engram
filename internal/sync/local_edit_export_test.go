package sync

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Gentleman-Programming/engram/internal/store"
)

// stampObservation pins an observation's timestamps so version comparisons do
// not depend on the host clock.
func stampObservation(t *testing.T, s *store.Store, id int64, updated string) {
	t.Helper()
	if _, err := s.DB().Exec("UPDATE observations SET created_at='2025-01-01 09:00:00', updated_at=? WHERE id=?", updated, id); err != nil {
		t.Fatalf("stamp observation: %v", err)
	}
}

// stampSessions keeps session start times behind every stamped chunk time.
func stampSessions(t *testing.T, s *store.Store) {
	t.Helper()
	if _, err := s.DB().Exec("UPDATE sessions SET started_at='2025-01-01 08:00:00'"); err != nil {
		t.Fatalf("stamp sessions: %v", err)
	}
}

// stampChunk pins the manifest time of one exported chunk.
func stampChunk(t *testing.T, sy *Syncer, chunkID, at string) {
	t.Helper()
	m, err := sy.readManifest()
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	for i := range m.Chunks {
		if m.Chunks[i].ID == chunkID {
			m.Chunks[i].CreatedAt = at
		}
	}
	if err := sy.writeManifest(m); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

func mustExport(t *testing.T, sy *Syncer, project string) *SyncResult {
	t.Helper()
	result, err := sy.Export("tester", project)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	return result
}

func mustImport(t *testing.T, sy *Syncer) {
	t.Helper()
	if _, err := sy.Import(); err != nil {
		t.Fatalf("import: %v", err)
	}
}

func mustSyncID(t *testing.T, s *store.Store, id int64) string {
	t.Helper()
	obs, err := s.GetObservation(id)
	if err != nil {
		t.Fatalf("get observation: %v", err)
	}
	return obs.SyncID
}

type twoStores struct {
	a, b   *store.Store
	sa, sb *Syncer
	params store.AddObservationParams
	id     int64
}

// newTwoStores shares one memory between two stores over one sync directory.
// A exports it at 09:30 and B imports it.
func newTwoStores(t *testing.T, project string) *twoStores {
	t.Helper()
	ts := &twoStores{a: newTestStore(t), b: newTestStore(t)}
	dir := filepath.Join(t.TempDir(), ".engram")
	ts.sa, ts.sb = New(ts.a, dir), New(ts.b, dir)
	if err := ts.a.CreateSession("host-a", "demo", "/synthetic/demo"); err != nil {
		t.Fatal(err)
	}
	ts.params = store.AddObservationParams{SessionID: "host-a", Project: "demo", Scope: "project", Type: "decision", Title: "Deploy target", Content: "original", TopicKey: "demo/deploy"}
	id, err := ts.a.AddObservation(ts.params)
	if err != nil {
		t.Fatal(err)
	}
	ts.id = id
	stampObservation(t, ts.a, id, "2025-01-01 09:00:00")
	stampSessions(t, ts.a)
	first := mustExport(t, ts.sa, project)
	stampChunk(t, ts.sa, first.ChunkID, "2025-01-01T09:30:00Z")
	mustImport(t, ts.sb)
	return ts
}

// exportUnrelatedFromB writes a chunk from B at 10:05 that does not touch A's memory.
func (ts *twoStores) exportUnrelatedFromB(t *testing.T, project string) {
	t.Helper()
	if err := ts.b.CreateSession("host-b", "demo", "/synthetic/demo"); err != nil {
		t.Fatal(err)
	}
	id, err := ts.b.AddObservation(store.AddObservationParams{SessionID: "host-b", Project: "demo", Scope: "project", Type: "decision", Title: "Unrelated", Content: "other"})
	if err != nil {
		t.Fatal(err)
	}
	stampObservation(t, ts.b, id, "2025-01-01 10:04:00")
	stampSessions(t, ts.b)
	result := mustExport(t, ts.sb, project)
	stampChunk(t, ts.sb, result.ChunkID, "2025-01-01T10:05:00Z")
}

func TestLocalEditOvertakenByUnrelatedRemoteChunk(t *testing.T) {
	for _, project := range []string{"demo", ""} {
		t.Run("project="+project, func(t *testing.T) {
			ts := newTwoStores(t, project)
			// Two saves to the same topic_key before A syncs again.
			for _, content := range []string{"second", "corrected"} {
				ts.params.Content = content
				if _, err := ts.a.AddObservation(ts.params); err != nil {
					t.Fatal(err)
				}
			}
			stampObservation(t, ts.a, ts.id, "2025-01-01 10:00:00")
			ts.exportUnrelatedFromB(t, project)
			mustImport(t, ts.sa)

			result := mustExport(t, ts.sa, project)
			if result.ObservationsExported != 1 {
				t.Fatalf("export = %+v, want the edited observation", result)
			}
			mustImport(t, ts.sb)
			remote, err := ts.b.GetObservationBySyncID(mustSyncID(t, ts.a, ts.id))
			if err != nil || remote.Content != "corrected" || remote.RevisionCount != 3 {
				t.Fatalf("edit not delivered: %+v %v", remote, err)
			}
			if again := mustExport(t, ts.sa, project); !again.IsEmpty {
				t.Fatalf("unchanged edit exported again: %+v", again)
			}
		})
	}
}

func TestLocalExportDoesNotPingPongImportedMemories(t *testing.T) {
	for _, project := range []string{"demo", ""} {
		for _, deletion := range []bool{false, true} {
			t.Run(fmt.Sprintf("project=%s/delete=%t", project, deletion), func(t *testing.T) {
				ts := newTwoStores(t, project)
				if deletion {
					if err := ts.a.DeleteObservation(ts.id, false); err != nil {
						t.Fatal(err)
					}
					if _, err := ts.a.DB().Exec("UPDATE observations SET deleted_at='2025-01-01 10:00:00', updated_at='2025-01-01 10:00:00' WHERE id=?", ts.id); err != nil {
						t.Fatal(err)
					}
				} else {
					ts.params.Content = "corrected"
					if _, err := ts.a.AddObservation(ts.params); err != nil {
						t.Fatal(err)
					}
					stampObservation(t, ts.a, ts.id, "2025-01-01 10:00:00")
				}
				syncID := ""
				if err := ts.a.DB().QueryRow("SELECT sync_id FROM observations WHERE id=?", ts.id).Scan(&syncID); err != nil {
					t.Fatal(err)
				}
				ts.exportUnrelatedFromB(t, project)
				mustImport(t, ts.sa)
				if result := mustExport(t, ts.sa, project); result.ObservationsExported != 1 {
					t.Fatalf("export = %+v, want the changed observation", result)
				}
				for round := 0; round < 3; round++ {
					mustImport(t, ts.sb)
					if result := mustExport(t, ts.sb, project); !result.IsEmpty {
						t.Fatalf("round %d: B re-exported imported memory: %+v", round, result)
					}
					mustImport(t, ts.sa)
					if result := mustExport(t, ts.sa, project); !result.IsEmpty {
						t.Fatalf("round %d: A exported again: %+v", round, result)
					}
				}
				var live int
				if err := ts.b.DB().QueryRow("SELECT COUNT(*) FROM observations WHERE sync_id=? AND deleted_at IS NULL", syncID).Scan(&live); err != nil {
					t.Fatal(err)
				}
				if want := map[bool]int{false: 1, true: 0}[deletion]; live != want {
					t.Fatalf("B live rows = %d, want %d", live, want)
				}
			})
		}
	}
}

func TestLocalExportComparesObservationVersions(t *testing.T) {
	type entry struct {
		updated string
		deleted bool // delete tombstone mutation at updated
	}
	for _, tc := range []struct {
		name       string
		history    []entry
		current    string
		chunkTime  string
		wantExport bool
	}{
		{"edit older than newest chunk", []entry{{updated: "2025-01-02 00:00:00"}}, "2025-01-03 00:00:00", "2025-06-01T00:00:00Z", true},
		{"RFC3339 history", []entry{{updated: "2025-01-02T01:00:00+01:00"}}, "2025-01-03 00:00:00", "2025-06-01T00:00:00Z", true},
		{"equal version", []entry{{updated: "2025-01-02T00:00:00Z"}}, "2025-01-02 00:00:00", "2025-01-01T00:00:00Z", false},
		{"newer exported version wins", []entry{{updated: "2025-01-04 00:00:00"}}, "2025-01-03 00:00:00", "2025-01-02T00:00:00Z", false},
		{"older snapshot listed after newer", []entry{{updated: "2025-01-04 00:00:00"}, {updated: "2025-01-02 00:00:00"}}, "2025-01-03 00:00:00", "2025-01-02T00:00:00Z", false},
		{"no readable version", []entry{{updated: ""}}, "2025-01-02 00:00:00", "2025-06-01T00:00:00Z", true},
		{"delete beats stale upsert", []entry{{updated: "2025-01-02 00:00:00"}, {updated: "2025-01-04 00:00:00", deleted: true}, {updated: "2025-01-02 00:00:00"}}, "2025-01-03 00:00:00", "2025-01-02T00:00:00Z", false},
		{"delete equal to local version", []entry{{updated: "2025-01-03 00:00:00", deleted: true}}, "2025-01-03 00:00:00", "2025-01-02T00:00:00Z", false},
		{"edit after delete", []entry{{updated: "2025-01-02 00:00:00", deleted: true}}, "2025-01-03 00:00:00", "2025-06-01T00:00:00Z", true},
		{"undated tombstone keeps the chunk time cutoff", []entry{{updated: "2025-01-02 00:00:00"}, {deleted: true}}, "2025-01-03 00:00:00", "2025-06-01T00:00:00Z", false},
	} {
		for _, mutations := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mutations=%t", tc.name, mutations), func(t *testing.T) {
				s := newTestStore(t)
				if err := s.CreateSession("host", "demo", "/synthetic/demo"); err != nil {
					t.Fatal(err)
				}
				id, err := s.AddObservation(store.AddObservationParams{SessionID: "host", Project: "demo", Type: "decision", Title: "Version", Content: "current"})
				if err != nil {
					t.Fatal(err)
				}
				stampObservation(t, s, id, tc.current)
				obs, err := s.GetObservation(id)
				if err != nil {
					t.Fatal(err)
				}
				session, err := s.GetSession("host")
				if err != nil {
					t.Fatal(err)
				}
				dir := filepath.Join(t.TempDir(), ".engram")
				writeLocalChunkFile(t, dir, "session", ChunkData{Sessions: []store.Session{*session}})
				manifest := &Manifest{Version: 1, Chunks: []ChunkEntry{{ID: "session", CreatedAt: "2025-01-01T00:00:00Z"}}}
				for i, h := range tc.history {
					history := *obs
					history.CreatedAt, history.UpdatedAt = "", h.updated
					var chunk ChunkData
					switch {
					case h.deleted:
						chunk.Mutations = []store.SyncMutation{{Entity: store.SyncEntityObservation, EntityKey: obs.SyncID, Op: store.SyncOpDelete, OccurredAt: h.updated, Payload: fmt.Sprintf(`{"sync_id":%q,"deleted":true,"hard_delete":true}`, obs.SyncID)}}
					case mutations:
						payload, err := json.Marshal(history)
						if err != nil {
							t.Fatal(err)
						}
						chunk.Mutations = []store.SyncMutation{{Entity: store.SyncEntityObservation, EntityKey: obs.SyncID, Op: store.SyncOpUpsert, Payload: string(payload)}}
					default:
						chunk.Observations = []store.Observation{history}
					}
					key := fmt.Sprintf("version-%d", i)
					writeLocalChunkFile(t, dir, key, chunk)
					manifest.Chunks = append(manifest.Chunks, ChunkEntry{ID: key, CreatedAt: tc.chunkTime})
				}
				writeManifestFile(t, dir, manifest)
				sy := New(s, dir)
				result := mustExport(t, sy, "demo")
				if got := result.ObservationsExported == 1; got != tc.wantExport {
					t.Fatalf("export = %+v, want observation=%t", result, tc.wantExport)
				}
				if again := mustExport(t, sy, "demo"); !again.IsEmpty {
					t.Fatalf("second export created a chunk: %+v", again)
				}
			})
		}
	}
}

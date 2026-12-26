package sync

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Gentleman-Programming/engram/internal/store"
)

func TestConsolidationPropagatesWithoutResurrectingSources(t *testing.T) {
	for _, project := range []string{"demo", ""} {
		t.Run("project="+project, func(t *testing.T) {
			ts := newTwoStores(t, project)
			second := ts.params
			second.Title, second.Content, second.TopicKey = "Rollback plan", "second", ""
			secondID, err := ts.a.AddObservation(second)
			if err != nil {
				t.Fatal(err)
			}
			stampObservation(t, ts.a, secondID, "2025-01-01 09:40:00")
			sources := []string{mustSyncID(t, ts.a, ts.id), mustSyncID(t, ts.a, secondID)}
			if _, err := ts.a.SaveRelation(store.SaveRelationParams{SyncID: "rel-sources", SourceID: sources[0], TargetID: sources[1]}); err != nil {
				t.Fatal(err)
			}
			result := mustExport(t, ts.sa, project)
			stampChunk(t, ts.sa, result.ChunkID, "2025-01-01T09:50:00Z")
			mustImport(t, ts.sb)

			params := store.ConsolidateParams{IDs: []int64{ts.id, secondID}, ExpectedProject: "demo", Overrides: store.ConsolidateOverrides{TopicKey: ts.params.TopicKey}}
			preview, err := ts.a.ConsolidateObservations(params)
			if err != nil {
				t.Fatal(err)
			}
			params.Confirm, params.Fingerprint = true, preview.Plan.Fingerprint
			out, err := ts.a.ConsolidateObservations(params)
			if err != nil {
				t.Fatal(err)
			}
			if result := mustExport(t, ts.sa, project); result.ObservationsExported != 3 {
				t.Fatalf("export = %+v, want the survivor and both deletions", result)
			}

			for round := 0; round < 3; round++ {
				mustImport(t, ts.sb)
				if result := mustExport(t, ts.sb, project); !result.IsEmpty {
					t.Fatalf("round %d: B created a chunk: %+v", round, result)
				}
				mustImport(t, ts.sa)
				if result := mustExport(t, ts.sa, project); !result.IsEmpty {
					t.Fatalf("round %d: A created a chunk: %+v", round, result)
				}
			}
			for name, s := range map[string]*store.Store{"a": ts.a, "b": ts.b} {
				survivor, err := s.GetObservationBySyncID(out.Survivor.SyncID)
				if err != nil || survivor.Content != out.Survivor.Content || survivor.RevisionCount != 2 {
					t.Fatalf("%s survivor = %+v %v", name, survivor, err)
				}
				for _, syncID := range sources {
					if _, err := s.GetObservationBySyncID(syncID); err == nil {
						t.Fatalf("%s: source %s is live", name, syncID)
					}
				}
				var live int
				if err := s.DB().QueryRow("SELECT COUNT(*) FROM observations WHERE deleted_at IS NULL").Scan(&live); err != nil {
					t.Fatal(err)
				}
				if live != 1 {
					t.Fatalf("%s live rows = %d, want 1", name, live)
				}
			}
			// A writer on B holding the source's revision cannot replace the survivor.
			stale := ts.params
			stale.SessionID, stale.Content = "host-a", fmt.Sprintf("stale %s", project)
			revision := 1
			stale.ExpectedRevision = &revision
			var conflict *store.RevisionConflictError
			if _, err := ts.b.AddObservation(stale); !errors.As(err, &conflict) {
				t.Fatalf("stale write on B: %v", err)
			}
		})
	}
}

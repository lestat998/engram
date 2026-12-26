package store

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// Fork rules for ConsolidateObservations: owner check, read-only preview, topic
// compare-and-swap safety, redaction and size, pins, relations and scopes.

const consolidateOwner = "proj-cons"

// confirmConsolidation previews params and confirms that exact preview.
func confirmConsolidation(t *testing.T, s *Store, params ConsolidateParams) *ConsolidateResult {
	t.Helper()
	preview, err := s.ConsolidateObservations(params)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	params.Confirm, params.Fingerprint = true, preview.Plan.Fingerprint
	out, err := s.ConsolidateObservations(params)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	return out
}

// assertConsolidationRefused checks that preview and confirm both refuse with
// want, return no plan and change nothing.
func assertConsolidationRefused(t *testing.T, s *Store, params ConsolidateParams, want error) {
	t.Helper()
	before := snapshotConsolidation(t, s)
	for _, confirm := range []bool{false, true} {
		params.Confirm, params.Fingerprint = confirm, "stale"
		res, err := s.ConsolidateObservations(params)
		if !errors.Is(err, want) || res != nil {
			t.Fatalf("confirm=%t: result=%+v error=%v, want no result and %v", confirm, res, err, want)
		}
	}
	assertConsolidationUnchanged(t, s, before)
}

func addTopicRevisions(t *testing.T, s *Store, topicKey string, contents ...string) int64 {
	t.Helper()
	var id int64
	for _, content := range contents {
		saved, err := s.AddObservation(AddObservationParams{SessionID: "ses-cons", Type: "decision", Title: topicKey, Content: content, Project: consolidateOwner, Scope: "project", TopicKey: topicKey})
		if err != nil {
			t.Fatalf("add topic revision: %v", err)
		}
		id = saved
	}
	return id
}

func liveTopicRows(t *testing.T, s *Store, topicKey string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM observations WHERE topic_key = ? AND project = ? AND scope = 'project' AND deleted_at IS NULL`, topicKey, consolidateOwner).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestConsolidateObservations_OwnerCheck(t *testing.T) {
	s, ids, _ := consolidateTestStore(t)
	assertConsolidationRefused(t, s, ConsolidateParams{IDs: ids, ExpectedProject: "other-project"}, ErrObservationProjectMismatch)
	assertConsolidationRefused(t, s, ConsolidateParams{IDs: ids}, ErrExpectedProjectRequired)
	assertConsolidationRefused(t, s, ConsolidateParams{IDs: ids, ExpectedProject: "  "}, ErrExpectedProjectRequired)

	// The assertion is compared as a canonical project name.
	out := confirmConsolidation(t, s, ConsolidateParams{IDs: ids, ExpectedProject: " Proj-Cons "})
	if out.Survivor == nil || derefString(out.Survivor.Project) != consolidateOwner {
		t.Fatalf("survivor = %+v", out.Survivor)
	}
}

// The owner is compared again inside the confirm transaction.
func TestConsolidateObservations_OwnerChangedAfterPreview(t *testing.T) {
	s, ids, _ := consolidateTestStore(t)
	params := ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner}
	preview, err := s.ConsolidateObservations(params)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MigrateProject(consolidateOwner, "proj-renamed"); err != nil {
		t.Fatal(err)
	}
	before := snapshotConsolidation(t, s)
	params.Confirm, params.Fingerprint = true, preview.Plan.Fingerprint
	res, err := s.ConsolidateObservations(params)
	if !errors.Is(err, ErrObservationProjectMismatch) || res != nil {
		t.Fatalf("result=%+v error=%v", res, err)
	}
	assertConsolidationUnchanged(t, s, before)
}

// The preview only reads, so it must not wait for another process's writer.
func TestConsolidateObservations_PreviewDoesNotTakeWriteLock(t *testing.T) {
	writer, reader := openStorePair(t)
	if err := writer.CreateSession("ses-cons", consolidateOwner, "/tmp/cons"); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, title := range []string{"One", "Two"} {
		id, _ := addTestObsSession(t, writer, "ses-cons", title, "decision", consolidateOwner, "project")
		ids = append(ids, id)
	}

	err := writer.withTx(func(*sql.Tx) error {
		_, err := reader.ConsolidateObservations(ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner})
		return err
	})
	if err != nil {
		t.Fatalf("preview during another writer: %v", err)
	}
}

func TestConsolidateObservations_TopicRevisionNeverOverwritesSurvivor(t *testing.T) {
	const topic = "architecture/head"
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, s *Store, ids []int64) []int64
		want int // survivor revision
	}{
		{"survivor takes a source topic", func(t *testing.T, s *Store, ids []int64) []int64 {
			return append(ids, addTopicRevisions(t, s, topic, "one", "two", "three"))
		}, 4},
		{"deleted memory held a higher revision", func(t *testing.T, s *Store, ids []int64) []int64 {
			old := addTopicRevisions(t, s, topic, "one", "two", "three", "four", "five")
			if err := s.DeleteObservation(old, false); err != nil {
				t.Fatal(err)
			}
			return append(ids, addTopicRevisions(t, s, topic, "recreated"))
		}, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ids, _ := consolidateTestStore(t)
			ids = tc.seed(t, s, ids)
			out := confirmConsolidation(t, s, ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner, Overrides: ConsolidateOverrides{TopicKey: topic}})
			if out.Survivor.RevisionCount != tc.want || out.Plan.Survivor.RevisionCount != tc.want {
				t.Fatalf("survivor revision = %d (plan %d), want %d", out.Survivor.RevisionCount, out.Plan.Survivor.RevisionCount, tc.want)
			}
			if got := liveTopicRows(t, s, topic); got != 1 {
				t.Fatalf("live topic rows = %d, want 1", got)
			}
			params := AddObservationParams{SessionID: "ses-cons", Type: "decision", Title: "stale writer", Content: "stale", Project: consolidateOwner, Scope: "project", TopicKey: topic}
			for stale := 0; stale < tc.want; stale++ {
				params.ExpectedRevision = revisionPtr(stale)
				var conflict *RevisionConflictError
				if _, err := s.AddObservation(params); !errors.As(err, &conflict) {
					t.Fatalf("expected_revision=%d: error = %v, want a revision conflict", stale, err)
				}
			}
			current, err := s.GetObservation(out.Survivor.ID)
			if err != nil || current.Content != out.Survivor.Content {
				t.Fatalf("survivor was overwritten: %+v %v", current, err)
			}
		})
	}
}

func TestConsolidateObservations_TopicHeldByOtherMemory(t *testing.T) {
	const topic = "architecture/head"
	s, ids, _ := consolidateTestStore(t)
	addTopicRevisions(t, s, topic, "unrelated holder")
	params := ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner, Overrides: ConsolidateOverrides{TopicKey: "Architecture/Head"}}
	assertConsolidationRefused(t, s, params, ErrConsolidateTopicConflict)
	if got := liveTopicRows(t, s, topic); got != 1 {
		t.Fatalf("live topic rows = %d, want 1", got)
	}
}

func TestConsolidateObservations_TopicTakenAfterPreview(t *testing.T) {
	const topic = "architecture/head"
	s, ids, _ := consolidateTestStore(t)
	params := ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner, Overrides: ConsolidateOverrides{TopicKey: topic}}
	preview, err := s.ConsolidateObservations(params)
	if err != nil {
		t.Fatal(err)
	}
	addTopicRevisions(t, s, topic, "written in between")
	before := snapshotConsolidation(t, s)
	params.Confirm, params.Fingerprint = true, preview.Plan.Fingerprint
	res, err := s.ConsolidateObservations(params)
	if !errors.Is(err, ErrConsolidateTopicConflict) || res != nil {
		t.Fatalf("result=%+v error=%v", res, err)
	}
	assertConsolidationUnchanged(t, s, before)
}

func TestConsolidateObservations_RedactsPrivateContent(t *testing.T) {
	t.Run("overrides", func(t *testing.T) {
		s, ids, _ := consolidateTestStore(t)
		out := confirmConsolidation(t, s, ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner, Overrides: ConsolidateOverrides{
			Title:   "Key <private>title-secret</private>",
			Content: "public <private>content-secret</private> tail",
		}})
		if out.Survivor.Title != "Key [REDACTED]" || !strings.HasPrefix(out.Survivor.Content, "public [REDACTED] tail\n\n") {
			t.Fatalf("survivor = %q / %q", out.Survivor.Title, out.Survivor.Content)
		}
		assertNoSecret(t, s, "secret<")
		assertNoSecret(t, s, "-secret")
	})

	// Sources written by sync or an import can still carry tags.
	t.Run("synthesized from sources", func(t *testing.T) {
		s, ids, _ := consolidateTestStore(t)
		if _, err := s.db.Exec(`UPDATE observations SET title = '<private>title-secret</private>', content = 'kept <private>content-secret</private>' WHERE id = ?`, ids[1]); err != nil {
			t.Fatal(err)
		}
		// A loose opening tag in one source must not pair with a closing tag in
		// another and swallow the text between them.
		if _, err := s.db.Exec(`UPDATE observations SET content = 'newest <private> loose' WHERE id = ?`, ids[2]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE observations SET content = 'oldest </private> closing' WHERE id = ?`, ids[0]); err != nil {
			t.Fatal(err)
		}
		out := confirmConsolidation(t, s, ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner})
		if strings.Contains(out.Survivor.Title+out.Survivor.Content, "-secret") {
			t.Fatalf("secret survived: %q / %q", out.Survivor.Title, out.Survivor.Content)
		}
		for _, kept := range []string{"loose", "kept [REDACTED]", "oldest"} {
			if !strings.Contains(out.Survivor.Content, kept) {
				t.Fatalf("content lost %q: %q", kept, out.Survivor.Content)
			}
		}
	})
}

// assertNoSecret checks that no live observation or survivor journal row holds
// the marker.
func assertNoSecret(t *testing.T, s *Store, marker string) {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT
		(SELECT count(*) FROM observations WHERE deleted_at IS NULL AND instr(title || content, ?) > 0) +
		(SELECT count(*) FROM sync_mutations WHERE instr(payload, ?) > 0)`, marker, marker).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%q was persisted in %d rows", marker, n)
	}
}

func TestConsolidateObservations_ContentLimit(t *testing.T) {
	s, ids, _ := consolidateTestStore(t)
	params := ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner, Overrides: ConsolidateOverrides{Content: "x"}}
	preview, err := s.ConsolidateObservations(params)
	if err != nil {
		t.Fatal(err)
	}
	footer := len(preview.Plan.Survivor.Content) - 1
	limit := s.cfg.MaxObservationLength

	params.Overrides.Content = strings.Repeat("x", limit-footer+1)
	assertConsolidationRefused(t, s, params, ErrConsolidateContentTooLong)

	params.Overrides.Content = strings.Repeat("x", limit-footer)
	out := confirmConsolidation(t, s, params)
	if len(out.Survivor.Content) != limit {
		t.Fatalf("content length = %d, want %d without truncation", len(out.Survivor.Content), limit)
	}
}

func TestConsolidateObservations_KeepsPin(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		s, ids, _ := consolidateTestStore(t)
		if pinned {
			if err := s.PinObservation(ids[0]); err != nil {
				t.Fatal(err)
			}
		}
		out := confirmConsolidation(t, s, ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner})
		if out.Survivor.Pinned != pinned || out.Plan.Survivor.Pinned != pinned {
			t.Fatalf("pinned source=%t: survivor=%t plan=%t", pinned, out.Survivor.Pinned, out.Plan.Survivor.Pinned)
		}
	}
}

func TestConsolidateObservations_PinAfterPreviewRefused(t *testing.T) {
	s, ids, _ := consolidateTestStore(t)
	params := ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner}
	preview, err := s.ConsolidateObservations(params)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PinObservation(ids[0]); err != nil {
		t.Fatal(err)
	}
	params.Confirm, params.Fingerprint = true, preview.Plan.Fingerprint
	if _, err := s.ConsolidateObservations(params); !errors.Is(err, ErrConsolidateFingerprintMismatch) {
		t.Fatalf("error = %v", err)
	}
}

// Relations keep pointing at the soft-deleted sources, as after mem_delete.
func TestConsolidateObservations_LeavesRelations(t *testing.T) {
	s, ids, syncIDs := consolidateTestStore(t)
	for _, rel := range []SaveRelationParams{
		{SyncID: "rel-judged", SourceID: syncIDs[0], TargetID: syncIDs[1]},
		{SyncID: "rel-pending", SourceID: syncIDs[2], TargetID: syncIDs[0]},
	} {
		if _, err := s.SaveRelation(rel); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.JudgeRelation(JudgeRelationParams{JudgmentID: "rel-judged", Relation: RelationRelated, MarkedByActor: "user", MarkedByKind: "human"}); err != nil {
		t.Fatal(err)
	}
	dump := func() string {
		var out string
		if err := s.db.QueryRow(`SELECT group_concat(sync_id || '|' || source_id || '|' || target_id || '|' || relation || '|' || judgment_status || '|' || updated_at, ';') FROM (SELECT * FROM memory_relations ORDER BY sync_id)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := dump()
	confirmConsolidation(t, s, ConsolidateParams{IDs: ids, ExpectedProject: consolidateOwner})
	if after := dump(); after != before {
		t.Fatalf("relations changed:\n%s\n%s", before, after)
	}
}

func TestConsolidateObservations_MixedScopes(t *testing.T) {
	s, ids, _ := consolidateTestStore(t)
	personal, _ := addTestObsSession(t, s, "ses-cons", "Personal note", "decision", consolidateOwner, "personal")
	assertConsolidationRefused(t, s, ConsolidateParams{IDs: []int64{ids[0], personal}, ExpectedProject: consolidateOwner}, ErrConsolidateMixedScope)

	other, _ := addTestObsSession(t, s, "ses-cons", "Other personal note", "decision", consolidateOwner, "personal")
	out := confirmConsolidation(t, s, ConsolidateParams{IDs: []int64{personal, other}, ExpectedProject: consolidateOwner})
	if out.Survivor.Scope != "personal" {
		t.Fatalf("scope = %q", out.Survivor.Scope)
	}
}

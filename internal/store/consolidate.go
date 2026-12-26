package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Consolidation merges N live observations into one survivor and soft-deletes
// the originals (ported from upstream engram 513cae20, #1782). The plan
// resolves every refusal before the first write; execution re-resolves inside
// the same transaction that mutates, so a fingerprint mismatch can never race a
// write. Relations and pending judgments keep pointing at the soft-deleted
// sources, as after DeleteObservation.

var (
	// ErrConsolidateNeedTwoSources rejects a consolidation of fewer than two
	// observations: merging one row into "one" is a no-op that would still
	// burn sync journal rows.
	ErrConsolidateNeedTwoSources = errors.New("consolidate needs at least two source observations")
	// ErrConsolidateDuplicateID rejects a source list that repeats an ID: the
	// operation is destructive, so ambiguous input is never guessed.
	ErrConsolidateDuplicateID = errors.New("consolidate source list contains duplicate ids")
	// ErrConsolidateMissingObservation covers both a nonexistent ID and an
	// already-soft-deleted source.
	ErrConsolidateMissingObservation = errors.New("consolidate source missing or already deleted")
	// ErrConsolidateCrossProject refuses sources that do not share one
	// canonical project: one consolidation is one contiguous sync range and
	// must never mix sync targets.
	ErrConsolidateCrossProject = errors.New("consolidate sources span multiple projects")
	// ErrConsolidateProvenanceCycle refuses a batch in which one live source's
	// consolidated_from section already lists another live source of the same
	// batch. The atomic flow cannot produce that shape — it only appears via
	// manual content tampering or a resurrected peer write — so it is refused
	// rather than propagated.
	ErrConsolidateProvenanceCycle = errors.New("consolidate provenance cycle detected")
	// ErrConsolidateFingerprintMismatch refuses a confirm whose sources
	// changed since the plan. The fresh plan is returned alongside so callers
	// re-plan instead of guessing.
	ErrConsolidateFingerprintMismatch = errors.New("consolidate sources changed since plan; re-plan required")
	// ErrExpectedProjectRequired and ErrObservationProjectMismatch guard the
	// caller's assertion of who owns the sources.
	ErrExpectedProjectRequired    = errors.New("expected_project is required")
	ErrObservationProjectMismatch = errors.New("observation project does not match expected_project")
	// ErrProjectRequired refuses a source with no resolvable project.
	ErrProjectRequired = errors.New("observation has no resolvable project")
	// ErrConsolidateMixedScope refuses to move a memory between scopes.
	ErrConsolidateMixedScope = errors.New("consolidate sources span multiple scopes")
	// ErrConsolidateTopicConflict keeps one live memory per topic, project and
	// scope.
	ErrConsolidateTopicConflict = errors.New("another live memory already holds that topic_key; add it to the sources or use a different topic_key")
	// ErrConsolidateContentTooLong refuses instead of truncating, because the
	// originals are deleted.
	ErrConsolidateContentTooLong = errors.New("consolidated content with provenance exceeds the maximum observation length")
)

// consolidatedFromMarker starts the provenance footer appended to every
// survivor's content, listing the source sync_ids.
const consolidatedFromMarker = "## consolidated_from"

// consolidateFingerprintVersion namespaces the plan fingerprint format so a
// future formula change cannot silently confirm against old fingerprints.
const consolidateFingerprintVersion = "consolidate:v2"

// consolidateSyncIDPattern matches observation sync ids inside a provenance
// footer. newSyncID's random path emits hex and its fallback emits decimal;
// both are covered by [0-9a-f]+.
var consolidateSyncIDPattern = regexp.MustCompile(`obs-[0-9a-f]+`)

// ConsolidateOverrides carries optional survivor fields. Zero values mean
// "synthesize from the sources", newest-first.
type ConsolidateOverrides struct {
	Title    string
	Content  string
	Type     string
	TopicKey string
}

// ConsolidateSurvivor is the planned survivor: explicit overrides already
// applied over the synthesized defaults.
type ConsolidateSurvivor struct {
	SessionID string
	Title     string
	Content   string
	Type      string
	Scope     string
	Project   string
	TopicKey  string
	// Pinned is set when any source is pinned.
	Pinned bool
	// RevisionCount is above every revision the topic has had, so a
	// compare-and-swap writer holding an older one conflicts.
	RevisionCount int
}

// ConsolidatePlan is the resolved, refusal-checked plan. Sources are ordered
// newest-first; Fingerprint binds the resolved source snapshots and survivor
// shown in this preview, not just source revision counters.
type ConsolidatePlan struct {
	IDs         []int64
	Sources     []Observation
	Survivor    ConsolidateSurvivor
	Project     string
	Fingerprint string
}

// ConsolidateParams selects sources, their expected owner project, overrides,
// and the plan/confirm protocol:
// Confirm=false is the dry-run default; Confirm=true requires the
// Fingerprint of the plan being confirmed. Changed source state or a changed
// resolved survivor requires a fresh preview and confirmation.
type ConsolidateParams struct {
	IDs             []int64
	ExpectedProject string
	Overrides       ConsolidateOverrides
	Confirm         bool
	Fingerprint     string
}

// ConsolidateResult carries the plan and, after a confirmed execution, the
// persisted survivor. On fingerprint mismatch the fresh plan is returned with
// ErrConsolidateFingerprintMismatch.
type ConsolidateResult struct {
	Plan     *ConsolidatePlan
	Survivor *Observation
}

// ConsolidateObservations merges the given live observations into one survivor
// (issue #242). Dry-run (Confirm=false) resolves and returns the plan without
// writing. Confirm re-resolves inside the mutation transaction and refuses on
// drift; the whole operation — survivor insert, source soft-deletes, and one
// sync journal row per state change — is a single transaction, so a failed
// insert can never leave the deletes applied.
func (s *Store) ConsolidateObservations(p ConsolidateParams) (*ConsolidateResult, error) {
	if len(p.IDs) < 2 {
		return nil, ErrConsolidateNeedTwoSources
	}
	owner, _ := NormalizeProject(strings.TrimSpace(p.ExpectedProject))
	if owner == "" {
		return nil, ErrExpectedProjectRequired
	}
	seen := make(map[int64]struct{}, len(p.IDs))
	for _, id := range p.IDs {
		if _, dup := seen[id]; dup {
			return nil, ErrConsolidateDuplicateID
		}
		seen[id] = struct{}{}
	}

	if !p.Confirm {
		// Read-only, so a preview never takes the write lock.
		tx, err := s.beginReadTxHook()
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		plan, err := s.buildConsolidationPlanTx(tx, p.IDs, owner, p.Overrides)
		if err != nil {
			return nil, err
		}
		return &ConsolidateResult{Plan: plan}, nil
	}

	var out *ConsolidateResult
	err := s.withTx(func(tx *sql.Tx) error {
		out = nil
		plan, err := s.buildConsolidationPlanTx(tx, p.IDs, owner, p.Overrides)
		if err != nil {
			return err
		}
		if plan.Fingerprint != p.Fingerprint {
			out = &ConsolidateResult{Plan: plan}
			return ErrConsolidateFingerprintMismatch
		}
		survivor, err := s.executeConsolidationTx(tx, plan)
		if err != nil {
			return err
		}
		out = &ConsolidateResult{Plan: plan, Survivor: survivor}
		return nil
	})
	return out, err
}

// buildConsolidationPlanTx resolves every refusal and synthesizes the
// survivor before the first write (the RescueNullProjectOwnership pattern).
// Sources are fetched live-only, so a missing or already-deleted ID refuses
// identically.
func (s *Store) buildConsolidationPlanTx(tx *sql.Tx, ids []int64, owner string, overrides ConsolidateOverrides) (*ConsolidatePlan, error) {
	sources := make([]Observation, 0, len(ids))
	for _, id := range ids {
		obs, err := s.getObservationTx(tx, id)
		if err == sql.ErrNoRows {
			return nil, ErrConsolidateMissingObservation
		}
		if err != nil {
			return nil, err
		}
		sources = append(sources, *obs)
	}
	// Newest-first: created_at strings are "2006-01-02 15:04:05" and sort
	// chronologically; the monotonic id breaks same-second ties.
	sort.SliceStable(sources, func(i, j int) bool {
		if sources[i].CreatedAt != sources[j].CreatedAt {
			return sources[i].CreatedAt > sources[j].CreatedAt
		}
		return sources[i].ID > sources[j].ID
	})

	// Canonical project per source (DeleteObservation resolution order).
	canonical := ""
	batchSyncIDs := make(map[string]struct{}, len(sources))
	for i := range sources {
		src := &sources[i]
		project := derefString(src.Project)
		if project == "" {
			resolved, err := s.resolveSessionProjectTx(tx, src.SessionID)
			if err != nil {
				return nil, err
			}
			project = resolved
		}
		project, _ = NormalizeProject(project)
		if project == "" {
			return nil, ErrProjectRequired
		}
		src.Project = nullableString(project)
		if i == 0 {
			canonical = project
		} else if project != canonical {
			return nil, ErrConsolidateCrossProject
		}
		batchSyncIDs[src.SyncID] = struct{}{}
	}
	if canonical != owner {
		return nil, ErrObservationProjectMismatch
	}
	for i := range sources {
		if normalizeScope(sources[i].Scope) != normalizeScope(sources[0].Scope) {
			return nil, ErrConsolidateMixedScope
		}
	}

	// Provenance cycle: a live source whose consolidated_from section already
	// lists another live source of this batch.
	for i := range sources {
		for _, listed := range consolidateSyncIDPattern.FindAllString(consolidateProvenanceSection(sources[i].Content), -1) {
			if _, hit := batchSyncIDs[listed]; hit {
				return nil, ErrConsolidateProvenanceCycle
			}
		}
	}

	newest := sources[0]
	survivor := ConsolidateSurvivor{
		SessionID: newest.SessionID,
		Type:      overrides.Type,
		Scope:     normalizeScope(newest.Scope),
		Project:   canonical,
		TopicKey:  normalizeTopicKey(overrides.TopicKey),
	}
	// Redact like a save. Each source is redacted on its own, so a loose tag in
	// one cannot pair with a tag in another and swallow the text between them.
	survivor.Title = stripPrivateTags(overrides.Title)
	if survivor.Title == "" {
		titles := make([]string, len(sources))
		for i := range sources {
			titles[i] = stripPrivateTags(sources[i].Title)
		}
		survivor.Title = strings.Join(titles, " · ")
	}
	if survivor.Type == "" {
		survivor.Type = newest.Type
	}
	baseContent := stripPrivateTags(overrides.Content)
	if baseContent == "" {
		contents := make([]string, len(sources))
		for i := range sources {
			contents[i] = stripPrivateTags(sources[i].Content)
		}
		baseContent = strings.Join(contents, "\n\n")
	}
	survivor.Content = consolidateContentWithProvenance(baseContent, sources)
	if len(survivor.Content) > s.cfg.MaxObservationLength {
		return nil, ErrConsolidateContentTooLong
	}
	for i := range sources {
		survivor.Pinned = survivor.Pinned || sources[i].Pinned
	}
	revision, err := consolidateRevisionTx(tx, survivor, sources)
	if err != nil {
		return nil, err
	}
	survivor.RevisionCount = revision

	fingerprint, err := consolidateFingerprint(sources, survivor)
	if err != nil {
		return nil, err
	}
	return &ConsolidatePlan{
		IDs:         ids,
		Sources:     sources,
		Survivor:    survivor,
		Project:     canonical,
		Fingerprint: fingerprint,
	}, nil
}

// consolidateRevisionTx picks the survivor's revision_count. Without a topic it
// is 1. With one, a live holder outside the batch is refused, and the survivor
// starts above every revision recorded for the topic, deleted rows included:
// compare-and-swap checks only the number, so a reused one would let a stale
// writer overwrite the survivor.
func consolidateRevisionTx(tx *sql.Tx, survivor ConsolidateSurvivor, sources []Observation) (int, error) {
	if survivor.TopicKey == "" {
		return 1, nil
	}
	highest := 0
	batch := make(map[int64]struct{}, len(sources))
	for i := range sources {
		batch[sources[i].ID] = struct{}{}
		// A legacy source can lack a stored project, which the query below needs.
		if derefString(sources[i].TopicKey) == survivor.TopicKey {
			highest = maxInt(highest, sources[i].RevisionCount)
		}
	}
	rows, err := tx.Query(
		`SELECT id, revision_count, deleted_at IS NULL FROM observations
		 WHERE topic_key = ? AND ifnull(project, '') = ? AND scope = ?`,
		survivor.TopicKey, survivor.Project, survivor.Scope,
	)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id       int64
			revision int
			live     bool
		)
		if err := rows.Scan(&id, &revision, &live); err != nil {
			return 0, err
		}
		if _, ok := batch[id]; live && !ok {
			return 0, ErrConsolidateTopicConflict
		}
		highest = maxInt(highest, revision)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return highest + 1, nil
}

// consolidateProvenanceSection returns the consolidated_from tail of a
// content string, or "" when the content carries no provenance footer.
func consolidateProvenanceSection(content string) string {
	idx := strings.Index(content, consolidatedFromMarker)
	if idx < 0 {
		return ""
	}
	return content[idx+len(consolidatedFromMarker):]
}

// consolidateContentWithProvenance appends the consolidated_from footer to
// the survivor content.
func consolidateContentWithProvenance(base string, sources []Observation) string {
	var b strings.Builder
	b.WriteString(strings.TrimRight(base, "\n"))
	b.WriteString("\n\n")
	b.WriteString(consolidatedFromMarker)
	b.WriteString("\n")
	for i := range sources {
		fmt.Fprintf(&b, "- %s\n", sources[i].SyncID)
	}
	return b.String()
}

// consolidateFingerprint binds full source state and the resolved survivor.
// Migration and diagnostic repair can change sources without advancing revision
// counters. JSON frames fields unambiguously; ID sorting makes input order inert.
func consolidateFingerprint(sources []Observation, survivor ConsolidateSurvivor) (string, error) {
	type sourceSnapshot struct {
		Observation
		Pinned bool `json:"pinned"` // Observation excludes this field from sync JSON.
	}
	ordered := make([]sourceSnapshot, len(sources))
	for i, source := range sources {
		ordered[i] = sourceSnapshot{Observation: source, Pinned: source.Pinned}
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	payload, err := json.Marshal(struct {
		Version  string
		Sources  []sourceSnapshot
		Survivor ConsolidateSurvivor
	}{consolidateFingerprintVersion, ordered, survivor})
	if err != nil {
		return "", fmt.Errorf("encode consolidation fingerprint: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(payload)), nil
}

// executeConsolidationTx mutates inside the caller's transaction: survivor
// INSERT first, its upsert journal row next, then one soft-delete plus journal
// row per source in ID order. This orders the local journal, not remote visibility:
// a peer may defer the survivor upsert if its parent session is missing.
// Journal rows follow DeleteObservation.
func (s *Store) executeConsolidationTx(tx *sql.Tx, plan *ConsolidatePlan) (*Observation, error) {
	syncID := newSyncID("obs")
	res, err := s.execHook(tx,
		`INSERT INTO observations (sync_id, session_id, type, title, content, tool_name, project, scope, topic_key, normalized_hash, revision_count, duplicate_count, pinned, last_seen_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, datetime('now'), datetime('now'))`,
		syncID, plan.Survivor.SessionID, plan.Survivor.Type, plan.Survivor.Title, plan.Survivor.Content,
		"mem_consolidate", plan.Survivor.Project, plan.Survivor.Scope, nullableString(plan.Survivor.TopicKey),
		hashNormalized(plan.Survivor.Content), plan.Survivor.RevisionCount, plan.Survivor.Pinned,
	)
	if err != nil {
		return nil, err
	}
	survivorID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}

	survivor, err := s.getObservationTx(tx, survivorID)
	if err != nil {
		return nil, err
	}
	if err := s.enqueueSyncMutationTx(tx, SyncEntityObservation, syncID, SyncOpUpsert, observationPayloadFromObservation(survivor)); err != nil {
		return nil, err
	}

	// ID-order deletes keep journal ranges deterministic.
	ordered := make([]Observation, len(plan.Sources))
	copy(ordered, plan.Sources)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })
	for i := range ordered {
		src := ordered[i]
		if _, err := s.execHook(tx,
			`UPDATE observations
			 SET deleted_at = datetime('now'),
			     updated_at = datetime('now')
			 WHERE id = ? AND deleted_at IS NULL`,
			src.ID,
		); err != nil {
			return nil, err
		}
		var deletedAt string
		if err := tx.QueryRow(`SELECT deleted_at FROM observations WHERE id = ?`, src.ID).Scan(&deletedAt); err != nil {
			return nil, err
		}
		if err := s.enqueueSyncMutationTx(tx, SyncEntityObservation, src.SyncID, SyncOpDelete, syncObservationPayload{
			SyncID:    src.SyncID,
			SessionID: src.SessionID,
			Project:   src.Project,
			Deleted:   true,
			DeletedAt: &deletedAt,
		}); err != nil {
			return nil, err
		}
	}

	return s.getObservationTx(tx, survivorID)
}

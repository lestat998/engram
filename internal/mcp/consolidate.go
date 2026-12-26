package mcp

// mem_consolidate is ported from upstream engram 8670b725 (#1825).

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	projectpkg "github.com/Gentleman-Programming/engram/internal/project"
	"github.com/Gentleman-Programming/engram/internal/store"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// MCP JSON numbers must round-trip exactly before becoming observation IDs.
const consolidateMaxJSONID = 9007199254740991

func registerConsolidate(srv *server.MCPServer, s *store.Store, allowlist map[string]bool, queue *writeQueue) {
	if !shouldRegister("mem_consolidate", allowlist) {
		return
	}
	srv.AddTool(
		mcp.NewTool("mem_consolidate",
			mcp.WithDescription("Merge two or more memories of one project into a new memory and soft-delete the originals. DESTRUCTIVE. Call it first without confirm: that is a preview and writes nothing. Show the user the preview (sources and resulting memory) and get their explicit approval BEFORE repeating the same arguments with confirm=true and the preview's fingerprint. If anything changed in between, the confirm is refused and returns a new preview: show that one and ask again. Never retry an uncertain write."),
			mcp.WithDeferLoading(true),
			mcp.WithTitleAnnotation("Consolidate Memories"),
			mcp.WithReadOnlyHintAnnotation(false),
			mcp.WithDestructiveHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(false),
			mcp.WithOpenWorldHintAnnotation(false),
			mcp.WithArray("ids_to_delete", mcp.Required(), mcp.Description("At least two distinct observation IDs to merge and soft-delete; all from the same project and scope"), mcp.Items(map[string]any{"type": "integer"})),
			mcp.WithString("new_title", mcp.Required(), mcp.Description("Title of the resulting memory")),
			mcp.WithString("new_content", mcp.Required(), mcp.Description("Content of the resulting memory; the source sync_ids are appended")),
			mcp.WithString("expected_project", mcp.Required(), mcp.Description("Project that owns every source. It is checked, never used to move memories")),
			mcp.WithString("type", mcp.Description("Type of the resulting memory (default: the newest source's)")),
			mcp.WithString("topic_key", mcp.Description("Topic key of the resulting memory; refused if a memory outside ids_to_delete holds it")),
			mcp.WithBoolean("confirm", mcp.Description("Default false: preview only. Set true only after the user approved the preview")),
			mcp.WithString("fingerprint", mcp.Description("Fingerprint from the preview; required when confirm=true")),
		),
		queuedWriteHandler(queue, handleConsolidate(s)),
	)
}

func parseConsolidateArguments(args map[string]any) (store.ConsolidateParams, error) {
	p := store.ConsolidateParams{}
	for key := range args {
		switch key {
		case "ids_to_delete", "new_title", "new_content", "expected_project", "type", "topic_key", "confirm", "fingerprint":
		default:
			return p, fmt.Errorf("unsupported argument %q; project, session and scope come from the sources", key)
		}
	}
	for key, target := range map[string]*string{"new_title": &p.Overrides.Title, "new_content": &p.Overrides.Content, "expected_project": &p.ExpectedProject} {
		v, ok := args[key].(string)
		if !ok || strings.TrimSpace(v) == "" {
			return p, fmt.Errorf("%s must be a non-empty string", key)
		}
		*target = v
	}
	ids, ok := args["ids_to_delete"].([]any)
	if !ok || len(ids) < 2 {
		return p, errors.New("ids_to_delete must be an array of at least two positive integer IDs")
	}
	for _, raw := range ids {
		n, ok := raw.(float64)
		if !ok || n < 1 || n > consolidateMaxJSONID || n != math.Trunc(n) {
			return p, errors.New("ids_to_delete must contain positive exact JSON integers")
		}
		p.IDs = append(p.IDs, int64(n))
	}
	for key, target := range map[string]*string{"type": &p.Overrides.Type, "topic_key": &p.Overrides.TopicKey, "fingerprint": &p.Fingerprint} {
		if raw, exists := args[key]; exists {
			v, ok := raw.(string)
			if !ok {
				return p, fmt.Errorf("%s must be a string", key)
			}
			*target = v
		}
	}
	if raw, exists := args["confirm"]; exists {
		v, ok := raw.(bool)
		if !ok {
			return p, errors.New("confirm must be a boolean")
		}
		p.Confirm = v
	}
	if p.Confirm && strings.TrimSpace(p.Fingerprint) == "" {
		return p, errors.New("fingerprint is required when confirm is true")
	}
	return p, nil
}

func consolidationPlanJSON(plan *store.ConsolidatePlan) map[string]any {
	s := plan.Survivor
	return map[string]any{
		"source_ids":  plan.IDs,
		"sources":     plan.Sources,
		"project":     plan.Project,
		"fingerprint": plan.Fingerprint,
		"survivor": map[string]any{
			"session_id": s.SessionID, "title": s.Title, "content": s.Content, "type": s.Type,
			"scope": s.Scope, "project": s.Project, "topic_key": s.TopicKey,
			"pinned": s.Pinned, "revision_count": s.RevisionCount,
		},
	}
}

func consolidationErrorResult(code string, err error, plan *store.ConsolidatePlan) *mcp.CallToolResult {
	body := map[string]any{"code": code, "error_code": code, "error": err.Error()}
	if plan != nil {
		body["plan"] = consolidationPlanJSON(plan)
	}
	out, marshalErr := jsonMarshal(body)
	if marshalErr != nil {
		return mcp.NewToolResultError("Failed to encode consolidation refusal: " + marshalErr.Error())
	}
	result := mcp.NewToolResultText(string(out))
	result.IsError = true
	return result
}

func consolidationErrorCode(err error) string {
	switch {
	case errors.Is(err, store.ErrConsolidateFingerprintMismatch):
		return "fingerprint_mismatch"
	case errors.Is(err, store.ErrObservationProjectMismatch):
		return "project_mismatch"
	case errors.Is(err, store.ErrConsolidateTopicConflict):
		return "topic_conflict"
	case errors.Is(err, store.ErrConsolidateContentTooLong):
		return "content_too_long"
	case errors.Is(err, store.ErrExpectedProjectRequired):
		return "invalid_arguments"
	}
	return "consolidation_refused"
}

func handleConsolidate(s *store.Store) server.ToolHandlerFunc {
	return func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		params, err := parseConsolidateArguments(req.GetArguments())
		if err != nil {
			return consolidationErrorResult("invalid_arguments", err, nil), nil
		}
		result, err := s.ConsolidateObservations(params)
		if err != nil {
			var plan *store.ConsolidatePlan
			if result != nil {
				plan = result.Plan
			}
			return consolidationErrorResult(consolidationErrorCode(err), err, plan), nil
		}

		text := "Preview only, nothing changed. Show this plan to the user and get their explicit approval before repeating the call with confirm=true and this fingerprint."
		extra := map[string]any{"status": "preview", "plan": consolidationPlanJSON(result.Plan)}
		if result.Survivor != nil {
			text = fmt.Sprintf("Consolidated %d memories into #%d", len(result.Plan.IDs), result.Survivor.ID)
			extra["status"] = "consolidated"
			extra["survivor"] = result.Survivor
			extra["soft_deleted_ids"] = result.Plan.IDs
		}
		owner := projectpkg.DetectionResult{Project: result.Plan.Project, Source: projectpkg.SourceExplicitOverride}
		return respondWithProject(owner, text, extra), nil
	}
}

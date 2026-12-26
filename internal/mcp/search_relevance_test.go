package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	mcppkg "github.com/mark3labs/mcp-go/mcp"
)

func TestHandleSearchRanksByRelevanceUnlessStrict(t *testing.T) {
	s := newMCPTestStore(t)
	seedMCPMatchModeFixture(t, s)
	h := handleSearch(s, MCPConfig{}, NewSessionActivity(10*time.Minute))
	const none = "No memories found for:"

	for _, tc := range []struct {
		name string
		args map[string]any
		want string // part of the result text
	}{
		{"omitted", map[string]any{}, "Found 3 memories:"},
		{"omitted with filter", map[string]any{"type": "bugfix"}, none},
		{"omitted without searchable terms", map[string]any{"query": `""`}, none},
		{"explicit any", map[string]any{"match_mode": "any"}, "Found 3 memories:"},
		{"explicit all without match", map[string]any{"match_mode": "all"}, none},
		{"explicit all", map[string]any{"query": "auth session", "match_mode": "all"}, "Found 1 memories:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"query": "auth compliance session", "project": "engram"}
			for k, v := range tc.args {
				args[k] = v
			}
			res, err := h(context.Background(), mcppkg.CallToolRequest{Params: mcppkg.CallToolParams{Arguments: args}})
			if err != nil || res.IsError {
				t.Fatalf("handleSearch: %v %s", err, callResultText(t, res))
			}
			if text := callResultText(t, res); !strings.Contains(text, tc.want) {
				t.Fatalf("result = %s\nwant it to contain %q", text, tc.want)
			}
		})
	}
}

func TestSearchToolDescribesKeywordsAndMatchModes(t *testing.T) {
	srv := NewServer(newMCPTestStore(t))
	properties := srv.ListTools()["mem_search"].Tool.InputSchema.Properties
	description := func(name string) string {
		t.Helper()
		property, ok := properties[name].(map[string]any)
		if !ok {
			t.Fatalf("mem_search has no %q property", name)
		}
		text, _ := property["description"].(string)
		return text
	}
	const query = "2-3 distinctive keywords, not a full sentence, in the language the memories are stored in. Translate the user's question into that language first if it differs."
	if got := description("query"); got != query {
		t.Errorf("query description = %q, want %q", got, query)
	}
	const matchMode = `Token matching. Omit for the default: any token matches, with the first half of the results reserved for the best full matches and the rest by relevance. "any": any token matches, by relevance only. "all": every token must match (FTS5 AND) and nothing may be returned. Any other value returns an error.`
	if got := description("match_mode"); got != matchMode {
		t.Errorf("match_mode description = %q, want %q", got, matchMode)
	}
}

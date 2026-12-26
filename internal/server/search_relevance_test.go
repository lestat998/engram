package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/Gentleman-Programming/engram/internal/store"
)

func TestSearchHTTPRanksByRelevanceUnlessStrict(t *testing.T) {
	st := newServerTestStore(t)
	for _, project := range []string{"alpha", "beta"} {
		if err := st.CreateSession("s-"+project, project, ""); err != nil {
			t.Fatal(err)
		}
	}
	add := func(title, project, scope, typ, topic string) {
		t.Helper()
		if _, err := st.AddObservation(store.AddObservationParams{SessionID: "s-" + project, Project: project, Scope: scope, Type: typ, Title: title, Content: "body of " + title, TopicKey: topic}); err != nil {
			t.Fatal(err)
		}
	}
	add("aurora base", "alpha", "project", "decision", "decision/aurora-base")
	add("nebula base", "alpha", "project", "decision", "")
	add("aurora other type", "alpha", "project", "bugfix", "")
	add("aurora other scope", "alpha", "personal", "decision", "")
	add("aurora other project", "beta", "project", "decision", "")
	h := New(st, 0).Handler()

	get := func(t *testing.T, query, params string) []string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q="+url.QueryEscape(query)+params, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		var rows []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		var titles []string
		for _, row := range rows {
			titles = append(titles, row["title"].(string))
		}
		return titles
	}
	const filters = "&project=alpha&scope=project&type=decision"

	for _, tc := range []struct {
		name, query, params string
		want                []string
	}{
		{"omitted keeps every filter", "aurora nebula", filters, []string{"aurora base", "nebula base"}},
		{"explicit any keeps every filter", "aurora nebula", filters + "&match_mode=any", []string{"aurora base", "nebula base"}},
		{"explicit all without match", "aurora nebula", filters + "&match_mode=all", nil},
		{"explicit all", "aurora base", filters + "&match_mode=all", []string{"aurora base"}},
		{"query without searchable terms stays empty", `""`, filters, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			titles := get(t, tc.query, tc.params)
			slices.Sort(titles)
			if !slices.Equal(titles, tc.want) {
				t.Errorf("titles = %q, want %q", titles, tc.want)
			}
		})
	}

	// The parts of a topic key also match by relevance, after the exact match.
	t.Run("exact topic key comes first", func(t *testing.T) {
		titles := get(t, "decision/aurora-base", filters)
		if len(titles) != 2 || titles[0] != "aurora base" || titles[1] != "nebula base" {
			t.Fatalf("titles = %q, want the topic owner first and once", titles)
		}
	})

	t.Run("limit applies by default", func(t *testing.T) {
		if titles := get(t, "aurora nebula", filters+"&limit=1"); len(titles) != 1 {
			t.Fatalf("limited search returned %q, want 1 row", titles)
		}
	})
}

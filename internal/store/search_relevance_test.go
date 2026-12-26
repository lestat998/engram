package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// seedRelevance stores one memory per content, titled with its first line.
func seedRelevance(t *testing.T, contents ...string) *Store {
	t.Helper()
	s := newTestStore(t)
	if err := s.CreateSession("s-relevance", "engram", "/tmp"); err != nil {
		t.Fatal(err)
	}
	for _, content := range contents {
		title, _, _ := strings.Cut(content, "\n")
		addRelevance(t, s, AddObservationParams{Title: title, Content: content})
	}
	return s
}

// addRelevance stores one memory, filling the fields a test does not care about.
func addRelevance(t *testing.T, s *Store, p AddObservationParams) {
	t.Helper()
	p.SessionID = "s-relevance"
	if p.Type == "" {
		p.Type = "bugfix"
	}
	if p.Project == "" {
		p.Project = "engram"
	}
	if p.Scope == "" {
		p.Scope = "project"
	}
	if _, err := s.AddObservation(p); err != nil {
		t.Fatal(err)
	}
}

func searchTitlesOpts(t *testing.T, s *Store, query string, opts SearchOptions) []string {
	t.Helper()
	results, err := s.Search(query, opts)
	if err != nil {
		t.Fatalf("Search(%q, %+v): %v", query, opts, err)
	}
	titles := []string{}
	for _, r := range results {
		titles = append(titles, r.Title)
	}
	return titles
}

func searchTitlesLimit(t *testing.T, s *Store, query, mode string, limit int) []string {
	t.Helper()
	return searchTitlesOpts(t, s, query, SearchOptions{Project: "engram", MatchMode: mode, Limit: limit})
}

func searchTitles(t *testing.T, s *Store, query, mode string) []string {
	t.Helper()
	return searchTitlesLimit(t, s, query, mode, 10)
}

func TestSearchDefaultMatchesAnyTerm(t *testing.T) {
	s := seedRelevance(t, "aurora nebula quasar", "aurora gateway", "nebula cache", "unrelated note")
	if got := searchTitles(t, s, "aurora nebula quasar", ""); len(got) != 3 || got[0] != "aurora nebula quasar" {
		t.Fatalf("default search = %q, want the full match first and both partial ones", got)
	}
	if got := searchTitles(t, s, "aurora cache", "all"); len(got) != 0 {
		t.Fatalf("explicit all = %q, want nothing", got)
	}
}

func TestSearchDefaultReservesHalfForFullMatches(t *testing.T) {
	filler := strings.Repeat("long filler text about other things ", 20)
	// Full matches mention both terms once in a long body, so partial matches
	// with a term in the title score higher.
	var contents []string
	for i := range 8 {
		contents = append(contents, fmt.Sprintf("full %d\n%s aurora nebula", i, filler))
	}
	for i := range 6 {
		contents = append(contents, fmt.Sprintf("aurora aurora %d", i))
	}
	contents = append(contents, "both\n"+filler+"quasar pulsar", "quasar quasar", "quasar quasar quasar")
	for i := range 40 {
		contents = append(contents, fmt.Sprintf("unrelated note %d", i))
	}
	s := seedRelevance(t, contents...)

	for _, tc := range []struct {
		name, query           string
		limit, full, reserved int
	}{
		{"eight full matches, limit 10", "aurora nebula", 10, 8, 5},
		{"odd limit rounds up", "aurora nebula", 5, 8, 3},
		{"limit 1 is a full match", "aurora nebula", 1, 8, 1},
		{"fewer full matches than reserved places", "quasar pulsar", 10, 1, 1},
		{"no full match", "quasar nebula", 10, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			all := searchTitlesLimit(t, s, tc.query, "all", 20)
			ranked := searchTitlesLimit(t, s, tc.query, "any", 20)
			if len(all) != tc.full || slices.Contains(all, ranked[0]) {
				t.Fatalf("fixture: %d full matches, best any %q; want %d and a partial match", len(all), ranked[0], tc.full)
			}
			want := slices.Clone(all[:tc.reserved])
			for _, title := range ranked {
				if len(want) < tc.limit && !slices.Contains(want, title) {
					want = append(want, title)
				}
			}
			if got := searchTitlesLimit(t, s, tc.query, "", tc.limit); !slices.Equal(got, want) {
				t.Fatalf("default = %q\nwant %q", got, want)
			}
		})
	}
}

func TestSearchDefaultRanksWithTheLongestTerms(t *testing.T) {
	s := seedRelevance(t, "kubernetes rollout", "zinc")
	twelve := "zinc kubernetes aaaa bbbb cccc dddd eeee ffff gggg hhhh iiii jjjj"
	for _, tc := range []struct {
		name, query, mode string
		want              []string
	}{
		{"twelve terms are all used", twelve, "", []string{"kubernetes rollout", "zinc"}},
		{"repeated terms do not count", twelve + " ZINC kubernetes?", "", []string{"kubernetes rollout", "zinc"}},
		{"longer terms displace the shortest", twelve + " kkkkk", "", []string{"kubernetes rollout", "zinc"}},
		{"a shorter term is dropped", strings.ReplaceAll(twelve, "aaaa", "aaaaa bbbbb ccccc ddddd eeeee fffff ggggg hhhhh iiiii jjjjj kkkkk"), "", []string{"kubernetes rollout"}},
		{"ties keep the first terms", "kubernetes aaaa bbbb cccc dddd eeee ffff gggg hhhh iiii jjjj kkkk zinc", "", []string{"kubernetes rollout"}},
		{"explicit any uses every term", "kubernetes aaaa bbbb cccc dddd eeee ffff gggg hhhh iiii jjjj kkkk zinc", "any", []string{"kubernetes rollout", "zinc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := searchTitles(t, s, tc.query, tc.mode)
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("query %q mode %q = %q, want %q", tc.query, tc.mode, got, tc.want)
			}
		})
	}
}

func TestSearchDefaultCountsRepeatedTermsOnce(t *testing.T) {
	contents := []string{"quasar", "aurora one", "aurora two", "aurora three"}
	for i := range 20 {
		contents = append(contents, fmt.Sprintf("unrelated note %d", i))
	}
	s := seedRelevance(t, contents...)
	query := strings.Repeat("aurora Aurora ", 50) + "quasar"
	if got, want := searchTitles(t, s, query, ""), searchTitles(t, s, "aurora quasar", ""); !slices.Equal(got, want) {
		t.Fatalf("repeated terms = %q, want the order of the distinct terms %q", got, want)
	}
}

func TestSearchDefaultKeepsExactTopicKeyFirst(t *testing.T) {
	s := seedRelevance(t, "decision/aurora-key decision/aurora-key", "decision/aurora-key notes")
	addRelevance(t, s, AddObservationParams{Title: "owner", Content: "plain", TopicKey: "decision/aurora-key"})
	got := searchTitles(t, s, "decision/aurora-key", "")
	if len(got) != 3 || got[0] != "owner" || slices.Contains(got[1:], "owner") {
		t.Fatalf("default = %q, want the topic owner first and only once", got)
	}
}

func TestSearchDefaultNeverDropsTopicKeyMatches(t *testing.T) {
	s := seedRelevance(t, "decision aurora key one", "decision aurora key two", "decision aurora key three")
	owners := []string{"owner a", "owner b", "owner c"}
	for i, title := range owners {
		addRelevance(t, s, AddObservationParams{Title: title, Content: "plain " + title, Project: fmt.Sprintf("p%d", i), TopicKey: "decision/aurora-key"})
	}
	for _, tc := range []struct{ limit, total, owned int }{
		{limit: 1, total: 1, owned: 1},
		{limit: 2, total: 2, owned: 2},
		{limit: 4, total: 4, owned: 3},
		{limit: 10, total: 6, owned: 3},
	} {
		got := searchTitlesOpts(t, s, "decision/aurora-key", SearchOptions{Limit: tc.limit})
		if len(got) != tc.total {
			t.Fatalf("limit %d = %q, want %d results", tc.limit, got, tc.total)
		}
		for i, title := range got {
			if slices.Contains(owners, title) != (i < tc.owned) {
				t.Fatalf("limit %d = %q, want the %d topic owners first", tc.limit, got, tc.owned)
			}
		}
		sorted := slices.Clone(got)
		slices.Sort(sorted)
		if len(slices.Compact(sorted)) != tc.total {
			t.Fatalf("limit %d = %q, want no duplicates", tc.limit, got)
		}
	}
}

func TestSearchDefaultAppliesFiltersToBothPasses(t *testing.T) {
	s := seedRelevance(t)
	addRelevance(t, s, AddObservationParams{Title: "full", Content: "aurora nebula"})
	addRelevance(t, s, AddObservationParams{Title: "partial", Content: "nebula"})
	for _, words := range []string{"aurora nebula", "aurora"} {
		kind := strings.ReplaceAll(words, " ", "-")
		addRelevance(t, s, AddObservationParams{Title: "other type " + kind, Content: words, Type: "decision"})
		addRelevance(t, s, AddObservationParams{Title: "other project " + kind, Content: words, Project: "beta"})
		addRelevance(t, s, AddObservationParams{Title: "other scope " + kind, Content: words, Scope: "personal"})
	}
	got := searchTitlesOpts(t, s, "aurora nebula", SearchOptions{Type: "bugfix", Project: "engram", Scope: "project", Limit: 10})
	if !slices.Equal(got, []string{"full", "partial"}) {
		t.Fatalf("filtered default = %q, want [full partial]", got)
	}
}

func TestSearchDefaultLimit(t *testing.T) {
	var contents []string
	for i := range 30 {
		contents = append(contents, fmt.Sprintf("aurora %d", i))
	}
	s := seedRelevance(t, contents...)
	for limit, want := range map[int]int{0: 10, -1: 10, 7: 7, 999: s.cfg.MaxSearchResults} {
		if got := searchTitlesLimit(t, s, "aurora nebula", "", limit); len(got) != want {
			t.Errorf("limit %d returned %d results, want %d", limit, len(got), want)
		}
	}
}

func TestSearchWithoutTermsIsEmpty(t *testing.T) {
	s := seedRelevance(t, "aurora")
	for _, query := range []string{`""`, `"" ""`, "   ", "?!...", "¿¡", `"`} {
		for _, mode := range []string{"", "any", "all"} {
			if got := searchTitles(t, s, query, mode); len(got) != 0 {
				t.Errorf("query %q mode %q = %q, want nothing", query, mode, got)
			}
		}
	}
}

func TestSearchDefaultWithLimitOneReturnsTheFullMatch(t *testing.T) {
	filler := strings.Repeat("long filler text about other things ", 20)
	s := seedRelevance(t, "full\n"+filler+"aurora nebula", "aurora partial", "nebula partial")
	if ranked := searchTitlesLimit(t, s, "aurora nebula", "any", 1); len(ranked) != 1 || ranked[0] == "full" {
		t.Fatalf("any = %q, want a partial match to rank first", ranked)
	}
	if got := searchTitlesLimit(t, s, "aurora nebula", "", 1); !slices.Equal(got, []string{"full"}) {
		t.Fatalf("limit 1 = %q, want the full match", got)
	}
}

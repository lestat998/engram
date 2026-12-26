package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAddPromptStoresLongPromptWhole(t *testing.T) {
	ts := httptest.NewServer(New(newServerTestStore(t), 0).Handler())
	t.Cleanup(ts.Close)
	client := ts.Client()

	post := func(path string, body map[string]string) {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		resp, err := client.Post(ts.URL+path, "application/json", strings.NewReader(string(payload)))
		if err != nil {
			t.Fatalf("post %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("post %s status = %d", path, resp.StatusCode)
		}
	}

	content := strings.Repeat("a", 44_980) + " the final decision."
	post("/sessions", map[string]string{"id": "long-prompt", "project": "engram", "directory": "/tmp/engram"})
	post("/prompts", map[string]string{"session_id": "long-prompt", "project": "engram", "content": content})

	resp, err := client.Get(ts.URL + "/prompts/recent?project=engram&limit=1")
	if err != nil {
		t.Fatalf("get recent prompts: %v", err)
	}
	defer resp.Body.Close()
	var prompts []struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&prompts); err != nil {
		t.Fatalf("decode prompts: %v", err)
	}
	if len(prompts) != 1 {
		t.Fatalf("stored %d prompts, want 1", len(prompts))
	}
	if prompts[0].Content != content {
		t.Fatalf("stored length = %d, want %d", len(prompts[0].Content), len(content))
	}
}

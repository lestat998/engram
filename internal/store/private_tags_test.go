package store

import (
	"encoding/json"
	"os"
	"testing"
)

// The case table is shared with the Pi and OpenCode plugin tests so the three
// redactors cannot drift apart.
func TestStripPrivateTagsSharedCases(t *testing.T) {
	raw, err := os.ReadFile("../../plugin/pi/test/private-redaction-cases.json")
	if err != nil {
		t.Fatalf("read shared cases: %v", err)
	}
	var cases []struct{ Name, Input, Want string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("decode shared cases: %v", err)
	}
	if len(cases) == 0 {
		t.Fatal("no shared cases")
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			if got := stripPrivateTags(tc.Input); got != tc.Want {
				t.Fatalf("stripPrivateTags(%q) = %q, want %q", tc.Input, got, tc.Want)
			}
			// Adapters redact first and the store redacts again.
			if got := stripPrivateTags(tc.Want); got != tc.Want {
				t.Fatalf("second pass = %q, want %q", got, tc.Want)
			}
		})
	}
}

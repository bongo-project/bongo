package templates

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestSearchPageShowsHelpHint(t *testing.T) {
	tests := []struct {
		name    string
		query   string
		results []MessageSummary
		failed  bool
	}{
		{name: "empty query"},
		{name: "no results", query: "nothing"},
		{name: "failed", query: "a:", failed: true},
		{name: "results", query: "report", results: []MessageSummary{{UID: 1, Subject: "Report"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			err := SearchPage(tt.query, tt.results, 1, 1, len(tt.results), false, nil, tt.failed).Render(context.Background(), &buf)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			html := buf.String()
			if !strings.Contains(html, `class="search-syntax-hint`) {
				t.Fatal("hint paragraph missing")
			}
			if strings.Contains(html, "search.hint") {
				t.Error("hint shows the raw key instead of its text")
			}
			if !strings.Contains(html, "All words must match") {
				t.Error("hint text missing")
			}
			if !strings.Contains(html, `href="`+searchHelpURL+`"`) {
				t.Errorf("link to %s missing", searchHelpURL)
			}
			if !strings.Contains(html, `rel="noopener noreferrer"`) {
				t.Error("external link lacks rel=noopener noreferrer")
			}
		})
	}
}

package render

import (
	"strings"
	"testing"
)

func TestToHTMLSecurityAndGFM(t *testing.T) {
	src := strings.Join([]string{
		"## My Section",
		"",
		"- [x] Done",
		"",
		"| A | B |",
		"|---|---|",
		"| 1 | 2 |",
		"",
		`<script>alert(1)</script>`,
		`<img src=x onerror="alert(1)">`,
		`[click](javascript:alert(1))`,
	}, "\n")

	out, err := ToHTML(src)
	if err != nil {
		t.Fatalf("ToHTML: %v", err)
	}
	if !strings.Contains(out, `id="my-section"`) {
		t.Errorf("expected auto heading id, got: %s", out)
	}
	if !strings.Contains(out, "<table>") {
		t.Errorf("expected GFM table, got: %s", out)
	}
	for _, bad := range []string{"<script>", "onerror=", "javascript:"} {
		if strings.Contains(strings.ToLower(out), bad) {
			t.Errorf("rendered HTML leaked dangerous content %q: %s", bad, out)
		}
	}
}

func TestHeadingTitleHelpers(t *testing.T) {
	src := "\n\n# Lesson Plan\n\nBody text.\n"
	if got := ExtractTitle(src); got != "Lesson Plan" {
		t.Fatalf("ExtractTitle = %q, want %q", got, "Lesson Plan")
	}
	if got := StripMatchingLeadingH1(src, "lesson plan"); got != "Body text.\n" {
		t.Fatalf("StripMatchingLeadingH1 = %q, want %q", got, "Body text.\n")
	}
	if got := StripMatchingLeadingH1(src, "Different Title"); got != src {
		t.Fatalf("StripMatchingLeadingH1 should preserve non-matching H1, got %q", got)
	}
	if got := ExtractTitle("## Not H1\n\nBody"); got != "" {
		t.Fatalf("ExtractTitle on H2 = %q, want empty", got)
	}
}

func TestHeadingEdgeCases(t *testing.T) {
	if got := ExtractTitle(""); got != "" {
		t.Errorf("empty ExtractTitle = %q", got)
	}
	if got := ExtractTitle("\ufeff# BOM Title\n\nBody"); got != "BOM Title" {
		t.Errorf("BOM ExtractTitle = %q", got)
	}
	if got := ExtractTitle("#\tTab Title ###\n\nBody"); got != "Tab Title" {
		t.Errorf("tab/trailing hashes ExtractTitle = %q", got)
	}
	if got := StripMatchingLeadingH1("# A\n\nBody", "  a  "); got != "Body" {
		t.Errorf("case/space StripMatchingLeadingH1 = %q", got)
	}
	if got := StripMatchingLeadingH1("plain", ""); got != "plain" {
		t.Errorf("empty title changed source: %q", got)
	}
}

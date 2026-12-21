package page

import (
	"html/template"
	"strings"
	"testing"
)

func TestRenderTemplates(t *testing.T) {
	out, err := RenderPage(PageData{
		Title:   "My Title",
		Meta:    "June 1, 2026",
		Body:    template.HTML("<p>Hello</p>"),
		RawURL:  "/p/abc/raw",
		TextURL: "/p/abc/text",
		Views:   1,
	})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	body := string(out)
	for _, want := range []string{"<title>My Title</title>", "June 1, 2026", "<p>Hello</p>", "/p/abc/raw", "/p/abc/text", "1 view", "Export", "Markdown (.md)", "Plain text (.txt)", "PDF (print)"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q: %s", want, body)
		}
	}

	out, err = RenderUnlock(UnlockData{Action: "/p/abc/unlock"})
	if err != nil {
		t.Fatalf("RenderUnlock: %v", err)
	}
	if !strings.Contains(string(out), `action="/p/abc/unlock"`) || strings.Contains(string(out), "Incorrect password") {
		t.Errorf("unlock without error unexpected: %s", out)
	}
	out, err = RenderUnlock(UnlockData{Action: "/p/abc/unlock", Error: true})
	if err != nil {
		t.Fatalf("RenderUnlock error: %v", err)
	}
	if !strings.Contains(string(out), "Incorrect password") {
		t.Errorf("unlock error missing message: %s", out)
	}

	out, err = RenderError(ErrorData{Title: "Not found", Message: "Gone"})
	if err != nil {
		t.Fatalf("RenderError: %v", err)
	}
	if !strings.Contains(string(out), "<h1>Not found</h1>") || !strings.Contains(string(out), "<p>Gone</p>") {
		t.Errorf("error page unexpected: %s", out)
	}

	// Template execution errors are wrapped and returned.
	bad := template.Must(template.New("bad").Parse(`{{template "missing" .}}`))
	if _, err := render(bad, "bad", nil); err == nil || !strings.Contains(err.Error(), "render bad") {
		t.Errorf("render error = %v", err)
	}
}

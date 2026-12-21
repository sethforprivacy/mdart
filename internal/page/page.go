// Package page renders the reader page, password-unlock form, and HTML error
// pages from embedded templates.
package page

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
)

//go:embed templates/*.html
var templatesFS embed.FS

var (
	pageTmpl   = template.Must(template.ParseFS(templatesFS, "templates/page.html"))
	unlockTmpl = template.Must(template.ParseFS(templatesFS, "templates/unlock.html"))
	errorTmpl  = template.Must(template.ParseFS(templatesFS, "templates/error.html"))
)

// PageData is the model for the reader page.
type PageData struct {
	Title   string
	Meta    string        // small muted line under the title (e.g. date)
	Body    template.HTML // rendered markdown fragment (trusted)
	RawURL  string        // link to the raw markdown endpoint
	TextURL string        // link to the plain-text export endpoint
	Views   int
}

// UnlockData is the model for the password gate form.
type UnlockData struct {
	Action string // form action URL
	Error  bool
}

// ErrorData is the model for browser-facing HTML error pages.
type ErrorData struct {
	Title   string
	Message string
}

// RenderPage writes the reader page for a document.
func RenderPage(data PageData) ([]byte, error) { return render(pageTmpl, "page", data) }

// RenderUnlock writes the password-unlock form.
func RenderUnlock(data UnlockData) ([]byte, error) { return render(unlockTmpl, "unlock", data) }

// RenderError writes a minimal HTML error page.
func RenderError(data ErrorData) ([]byte, error) { return render(errorTmpl, "error", data) }

func render(t *template.Template, name string, data any) ([]byte, error) {
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, data); err != nil {
		return nil, fmt.Errorf("render %s: %w", name, err)
	}
	return buf.Bytes(), nil
}

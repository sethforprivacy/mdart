package httpx

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sethforprivacy/mdart/internal/page"
	"github.com/sethforprivacy/mdart/internal/store"
)

func TestVersionsRestoreAndConflictAPI(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	_, h := newTestServer(t, func() time.Time { return now })
	auth := "Bearer " + testToken

	w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"ver1","title":"V1","markdown":"# V1\n\none"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	var created docFull
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.Version != 1 {
		t.Fatalf("created version = %d, want 1", created.Version)
	}

	now = now.Add(time.Minute)
	w = apiReq(h, "PUT", "/api/v1/docs/ver1", auth, `{"title":"V2","markdown":"# V2\n\ntwo","baseVersion":1}`)
	if w.Code != http.StatusOK {
		t.Fatalf("update = %d %s", w.Code, w.Body.String())
	}
	var updated docFull
	_ = json.Unmarshal(w.Body.Bytes(), &updated)
	if updated.Version != 2 || updated.Title != "V2" || updated.Markdown != "# V2\n\ntwo" {
		t.Fatalf("updated = %+v", updated)
	}

	// Stale and invalid base versions.
	for _, tc := range []struct {
		body   string
		status int
		msg    string
	}{
		{`{"markdown":"stale","baseVersion":1}`, http.StatusConflict, "version conflict"},
		{`{"markdown":"x","baseVersion":0}`, http.StatusBadRequest, "baseVersion must be positive"},
		{`{"markdown":"x","baseVersion":-1}`, http.StatusBadRequest, "baseVersion must be positive"},
	} {
		w := apiReq(h, "PUT", "/api/v1/docs/ver1", auth, tc.body)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.msg) {
			t.Errorf("update %s = %d %s, want %d %q", tc.body, w.Code, w.Body.String(), tc.status, tc.msg)
		}
	}

	// Metadata-only update keeps the version.
	w = apiReq(h, "PUT", "/api/v1/docs/ver1", auth, `{"ttl":"2h","baseVersion":2}`)
	if w.Code != http.StatusOK {
		t.Fatalf("metadata update = %d %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &updated)
	if updated.Version != 2 || updated.ExpiresAt != now.Add(2*time.Hour).Unix() {
		t.Fatalf("metadata update = %+v", updated)
	}
	wantExpiry := updated.ExpiresAt
	if w := apiReq(h, "PUT", "/api/v1/docs/ver1", auth, `{"password":"pw1"}`); w.Code != http.StatusOK {
		t.Fatalf("password update = %d", w.Code)
	}

	w = apiReq(h, "GET", "/api/v1/docs/ver1/versions", auth, "")
	if w.Code != http.StatusOK {
		t.Fatalf("list versions = %d %s", w.Code, w.Body.String())
	}
	var versions []revisionMeta
	if err := json.Unmarshal(w.Body.Bytes(), &versions); err != nil {
		t.Fatalf("versions JSON: %v", err)
	}
	if len(versions) != 2 || versions[0].Version != 2 || versions[1].Version != 1 || versions[1].Title != "V1" {
		t.Fatalf("versions = %+v", versions)
	}
	w = apiReq(h, "GET", "/api/v1/docs/ver1/versions/1", auth, "")
	if w.Code != http.StatusOK {
		t.Fatalf("get version 1 = %d %s", w.Code, w.Body.String())
	}
	var rev revisionFull
	_ = json.Unmarshal(w.Body.Bytes(), &rev)
	if rev.Version != 1 || rev.Title != "V1" || rev.Markdown != "# V1\n\none" {
		t.Fatalf("revision = %+v", rev)
	}
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/v1/docs/ver1/versions/0", http.StatusBadRequest},
		{"/api/v1/docs/ver1/versions/abc", http.StatusBadRequest},
		{"/api/v1/docs/ver1/versions/99", http.StatusNotFound},
		{"/api/v1/docs/missing/versions/1", http.StatusNotFound},
		{"/api/v1/docs/ver1/versions", http.StatusOK},
	} {
		if w := apiReq(h, "GET", tc.path, auth, ""); w.Code != tc.status {
			t.Errorf("GET %s = %d, want %d (%s)", tc.path, w.Code, tc.status, w.Body.String())
		}
	}
	if w := apiReq(h, "GET", "/api/v1/docs/ver1/versions", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated versions = %d, want 401", w.Code)
	}

	// Restore copies version 1 forward as version 3, preserving password and expiry.
	now = now.Add(time.Minute)
	w = apiReq(h, "POST", "/api/v1/docs/ver1/restore", auth, `{"version":1}`)
	if w.Code != http.StatusOK {
		t.Fatalf("restore = %d %s", w.Code, w.Body.String())
	}
	var restored docFull
	_ = json.Unmarshal(w.Body.Bytes(), &restored)
	if restored.Version != 3 || restored.Title != "V1" || restored.Markdown != "# V1\n\none" ||
		!restored.Protected || restored.ExpiresAt != wantExpiry {
		t.Fatalf("restored = %+v", restored)
	}
	w = apiReq(h, "GET", "/api/v1/docs/ver1/versions", auth, "")
	_ = json.Unmarshal(w.Body.Bytes(), &versions)
	if len(versions) != 3 || versions[0].Version != 3 {
		t.Fatalf("versions after restore = %+v", versions)
	}
	for _, tc := range []struct {
		body   string
		status int
		msg    string
	}{
		{`{"version":0}`, http.StatusBadRequest, "version is required"},
		{`{"version":99}`, http.StatusNotFound, "version not found"},
		{`{}`, http.StatusBadRequest, "version is required"},
		{`not-json`, http.StatusBadRequest, "invalid JSON body"},
	} {
		w := apiReq(h, "POST", "/api/v1/docs/ver1/restore", auth, tc.body)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.msg) {
			t.Errorf("restore %s = %d %s, want %d %q", tc.body, w.Code, w.Body.String(), tc.status, tc.msg)
		}
	}
	if w := apiReq(h, "POST", "/api/v1/docs/missing/restore", auth, `{"version":1}`); w.Code != http.StatusNotFound {
		t.Errorf("restore missing = %d", w.Code)
	}
	if w := apiReq(h, "POST", "/api/v1/docs/ver1/restore", "", `{"version":1}`); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated restore = %d", w.Code)
	}
}

func TestExportEndpointsAndPageMenu(t *testing.T) {
	_, h := newTestServer(t, time.Now)
	auth := "Bearer " + testToken

	w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"exp1","title":"Report Q3","markdown":"# Report Q3\n\n- item one\n- item two\n"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}

	// Reader page exposes the Export menu and print support.
	vw := apiReq(h, "GET", "/p/exp1", "", "")
	if vw.Code != http.StatusOK {
		t.Fatalf("view = %d", vw.Code)
	}
	body := vw.Body.String()
	for _, want := range []string{
		`<summary>Export</summary>`,
		`href="/p/exp1/raw?download=1"`,
		`href="/p/exp1/text?download=1"`,
		`class="export-pdf"`,
		`window.print()`,
		`@media print`,
		`Markdown (.md)`,
		`Plain text (.txt)`,
		`PDF (print)`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if csp := vw.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'sha256-") {
		t.Errorf("CSP missing script hash: %q", csp)
	} else if start := strings.Index(body, "<script>"); start >= 0 {
		start += len("<script>")
		end := strings.Index(body[start:], "</script>")
		if end < 0 {
			t.Fatal("page script not closed")
		}
		sum := sha256.Sum256([]byte(body[start : start+end]))
		wantHash := "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
		if !strings.Contains(csp, wantHash) {
			t.Errorf("CSP hash does not match inline script: csp=%q want=%q", csp, wantHash)
		}
	} else {
		t.Error("page script missing")
	}

	// Raw markdown export: inline by default, attachment with ?download=1.
	rw := apiReq(h, "GET", "/p/exp1/raw", "", "")
	if rw.Code != http.StatusOK || rw.Body.String() != "# Report Q3\n\n- item one\n- item two\n" {
		t.Fatalf("raw = %d %q", rw.Code, rw.Body.String())
	}
	if rw.Header().Get("Content-Disposition") != "" {
		t.Errorf("inline raw unexpectedly attachment: %q", rw.Header().Get("Content-Disposition"))
	}
	rd := apiReq(h, "GET", "/p/exp1/raw?download=1", "", "")
	if rd.Code != http.StatusOK {
		t.Fatalf("raw download = %d", rd.Code)
	}
	assertDownload(t, rd.Header().Get("Content-Disposition"), "Report Q3.md")

	// Plain-text export.
	tw := apiReq(h, "GET", "/p/exp1/text", "", "")
	if tw.Code != http.StatusOK || !strings.HasPrefix(tw.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("text = %d %q", tw.Code, tw.Header().Get("Content-Type"))
	}
	text := tw.Body.String()
	for _, want := range []string{"Report Q3", "item one", "item two"} {
		if !strings.Contains(text, want) {
			t.Errorf("text export missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "# Report") {
		t.Errorf("text export kept markdown heading marker:\n%s", text)
	}
	td := apiReq(h, "GET", "/p/exp1/text?download=true", "", "")
	if td.Code != http.StatusOK {
		t.Fatalf("text download = %d", td.Code)
	}
	assertDownload(t, td.Header().Get("Content-Disposition"), "Report Q3.txt")

	// Management plain-text endpoint requires auth and supports download.
	if w := apiReq(h, "GET", "/api/v1/docs/exp1/text", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated management text = %d", w.Code)
	}
	aw := apiReq(h, "GET", "/api/v1/docs/exp1/text", auth, "")
	if aw.Code != http.StatusOK || !strings.Contains(aw.Body.String(), "item one") {
		t.Fatalf("management text = %d %q", aw.Code, aw.Body.String())
	}
	awd := apiReq(h, "GET", "/api/v1/docs/exp1/text?download=1", auth, "")
	assertDownload(t, awd.Header().Get("Content-Disposition"), "Report Q3.txt")
	if w := apiReq(h, "GET", "/api/v1/docs/missing/text", auth, ""); w.Code != http.StatusNotFound {
		t.Errorf("management text missing = %d", w.Code)
	}

	// Protected document: both exports stay behind the password gate.
	if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"sec1","title":"Secret","markdown":"hidden","password":"pw1"}`); w.Code != http.StatusCreated {
		t.Fatalf("create protected = %d", w.Code)
	}
	for _, path := range []string{"/p/sec1/raw", "/p/sec1/text"} {
		if w := apiReq(h, "GET", path, "", ""); w.Code != http.StatusUnauthorized || strings.TrimSpace(w.Body.String()) != "password required" {
			t.Errorf("locked %s = %d %q", path, w.Code, w.Body.String())
		}
	}
	// Unlocking the protected document allows text export too.
	form := "password=pw1"
	req := httptest.NewRequest("POST", "/p/sec1/unlock", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "203.0.113.50:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || len(rec.Result().Cookies()) == 0 {
		t.Fatalf("unlock protected = %d cookies=%d", rec.Code, len(rec.Result().Cookies()))
	}
	cookie := rec.Result().Cookies()[0]
	ureq := httptest.NewRequest("GET", "/p/sec1/text", nil)
	ureq.AddCookie(cookie)
	urec := httptest.NewRecorder()
	h.ServeHTTP(urec, ureq)
	if urec.Code != http.StatusOK || !strings.Contains(urec.Body.String(), "hidden") {
		t.Fatalf("unlocked text = %d %q", urec.Code, urec.Body.String())
	}

	// Missing document text returns 404 plain; missing version list is 404 JSON.
	if w := apiReq(h, "GET", "/p/missing/text", "", ""); w.Code != http.StatusNotFound {
		t.Errorf("missing text = %d", w.Code)
	}
	if w := apiReq(h, "GET", "/api/v1/docs/missing/versions", auth, ""); w.Code != http.StatusNotFound {
		t.Errorf("missing versions = %d", w.Code)
	}

	// Download filename helper edge cases.
	for _, tc := range []struct {
		title, id, ext, want string
	}{
		{"Report Q3", "id1", "md", "Report Q3.md"},
		{"", "id2", "txt", "id2.txt"},
		{"  a/b\\c\"d\x00e  ", "id3", "md", "abcde.md"},
		{strings.Repeat("x", 100), "id4", "txt", strings.Repeat("x", 80) + ".txt"},
	} {
		if got := downloadFilename(tc.title, tc.id, tc.ext); got != tc.want {
			t.Errorf("downloadFilename(%q,%q,%q) = %q, want %q", tc.title, tc.id, tc.ext, got, tc.want)
		}
	}
	for q, want := range map[string]bool{"": false, "0": false, "1": true, "true": true, "YES": true, "no": false} {
		r := httptest.NewRequest("GET", "/p/x/raw?download="+q, nil)
		if got := downloadRequested(r); got != want {
			t.Errorf("downloadRequested(%q) = %v, want %v", q, got, want)
		}
	}
}

func assertDownload(t *testing.T, header, wantName string) {
	t.Helper()
	if header == "" {
		t.Fatalf("missing Content-Disposition")
	}
	mediaType, params, err := mime.ParseMediaType(header)
	if err != nil {
		t.Fatalf("parse Content-Disposition %q: %v", header, err)
	}
	if mediaType != "attachment" || params["filename"] != wantName {
		t.Fatalf("Content-Disposition = %q, want attachment filename %q", header, wantName)
	}
}

func TestPageDataIncludesTextURL(t *testing.T) {
	out, err := page.RenderPage(page.PageData{
		Title: "T", Body: `<p>x</p>`, RawURL: "/p/a/raw", TextURL: "/p/a/text",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "/p/a/text?download=1") || !strings.Contains(string(out), `/p/a/raw?download=1`) {
		t.Fatalf("render page missing export URLs: %s", out)
	}
}

func TestNewEndpointsWithDeadStore(t *testing.T) {
	st, err := store.Open(store.Config{DBPath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	srv := New(st, Config{
		APIToken:     testToken,
		BaseURL:      "https://md.example.com",
		CookieSecret: []byte(testSecret),
		Version:      "test",
	})
	h := srv.Handler()
	auth := "Bearer " + testToken

	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/api/v1/docs", "", http.StatusInternalServerError},
		{"POST", "/api/v1/docs", `{"markdown":"x"}`, http.StatusInternalServerError},
		{"POST", "/api/v1/cleanup", `{"expired":true}`, http.StatusInternalServerError},
		{"POST", "/api/v1/cleanup", `{"olderThanDays":1}`, http.StatusInternalServerError},
		{"GET", "/api/v1/docs/missing/text", auth, http.StatusNotFound},
		{"GET", "/api/v1/docs/missing/versions", auth, http.StatusNotFound},
		{"GET", "/api/v1/docs/missing/versions/1", auth, http.StatusNotFound},
		{"POST", "/api/v1/docs/missing/restore", `{"version":1}`, http.StatusNotFound},
		{"GET", "/p/missing/text", "", http.StatusNotFound},
	} {
		w := apiReq(h, tc.method, tc.path, auth, tc.body)
		if w.Code != tc.status {
			t.Errorf("%s %s = %d, want %d (%s)", tc.method, tc.path, w.Code, tc.status, w.Body.String())
		}
	}
}

type faultyStore struct {
	store.Store
	failList, failCreate, failUpdate   bool
	failListRevisions, failGetRevision bool
	failSetPassword, failClearPassword bool
}

func (f *faultyStore) List() ([]store.Doc, error) {
	if f.failList {
		return nil, errors.New("injected list failure")
	}
	return f.Store.List()
}

func (f *faultyStore) Create(d store.Doc) error {
	if f.failCreate {
		return errors.New("injected create failure")
	}
	return f.Store.Create(d)
}

func (f *faultyStore) Update(id, title, markdown string, expiresAt, baseVersion int64) error {
	if f.failUpdate {
		return errors.New("injected update failure")
	}
	return f.Store.Update(id, title, markdown, expiresAt, baseVersion)
}

func (f *faultyStore) ListRevisions(id string) ([]store.Revision, error) {
	if f.failListRevisions {
		return nil, errors.New("injected list revisions failure")
	}
	return f.Store.ListRevisions(id)
}

func (f *faultyStore) GetRevision(id string, version int64) (store.Revision, error) {
	if f.failGetRevision {
		return store.Revision{}, errors.New("injected get revision failure")
	}
	return f.Store.GetRevision(id, version)
}

func (f *faultyStore) SetPassword(id, hash string) error {
	if f.failSetPassword {
		return errors.New("injected set password failure")
	}
	return f.Store.SetPassword(id, hash)
}

func (f *faultyStore) ClearPassword(id string) error {
	if f.failClearPassword {
		return errors.New("injected clear password failure")
	}
	return f.Store.ClearPassword(id)
}

func TestNewEndpointsStoreFailureBranches(t *testing.T) {
	base, err := store.Open(store.Config{DBPath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	now := time.Now().Unix()
	if err := base.Create(store.Doc{ID: "f1", Title: "T", Markdown: "body", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	fs := &faultyStore{Store: base}
	srv := New(fs, Config{
		APIToken: testToken, BaseURL: "https://md.example.com",
		CookieSecret: []byte(testSecret), Version: "test",
	})
	h := srv.Handler()
	auth := "Bearer " + testToken

	fs.failList = true
	if w := apiReq(h, "GET", "/api/v1/docs", auth, ""); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "list failed") {
		t.Errorf("list failure = %d %s", w.Code, w.Body.String())
	}
	fs.failCreate = true
	if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"markdown":"x"}`); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "create failed") {
		t.Errorf("create failure = %d %s", w.Code, w.Body.String())
	}
	fs.failListRevisions = true
	if w := apiReq(h, "GET", "/api/v1/docs/f1/versions", auth, ""); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "list revisions failed") {
		t.Errorf("list revisions failure = %d %s", w.Code, w.Body.String())
	}
	fs.failGetRevision = true
	if w := apiReq(h, "GET", "/api/v1/docs/f1/versions/1", auth, ""); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "get revision failed") {
		t.Errorf("get revision failure = %d %s", w.Code, w.Body.String())
	}
	if w := apiReq(h, "POST", "/api/v1/docs/f1/restore", auth, `{"version":1}`); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "restore failed") {
		t.Errorf("restore get revision failure = %d %s", w.Code, w.Body.String())
	}
	fs.failGetRevision = false
	fs.failUpdate = true
	if w := apiReq(h, "PUT", "/api/v1/docs/f1", auth, `{"markdown":"changed","baseVersion":1}`); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "update failed") {
		t.Errorf("update failure = %d %s", w.Code, w.Body.String())
	}
	if w := apiReq(h, "POST", "/api/v1/docs/f1/restore", auth, `{"version":1}`); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "restore failed") {
		t.Errorf("restore update failure = %d %s", w.Code, w.Body.String())
	}
	fs.failUpdate = false
	fs.failSetPassword = true
	if w := apiReq(h, "PUT", "/api/v1/docs/f1", auth, `{"password":"pw"}`); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "update failed") {
		t.Errorf("set password failure = %d %s", w.Code, w.Body.String())
	}
	fs.failSetPassword = false
	fs.failClearPassword = true
	if w := apiReq(h, "PUT", "/api/v1/docs/f1", auth, `{"password":""}`); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "update failed") {
		t.Errorf("clear password failure = %d %s", w.Code, w.Body.String())
	}
}

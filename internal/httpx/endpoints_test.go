package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sethforprivacy/mdart/internal/crypto"
)

func TestPublicReaderAndUnlock(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	srv, h := newTestServerWithConfig(t, func() time.Time { return now }, func(c *Config) {
		c.UnlockLimit = 100
	})
	auth := "Bearer " + testToken

	// Landing page is minimal HTML with security headers.
	w := apiReq(h, "GET", "/", "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<h1>mdart</h1>") {
		t.Fatalf("landing = %d %q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("landing CSP = %q", w.Header().Get("Content-Security-Policy"))
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("landing Cache-Control = %q", w.Header().Get("Cache-Control"))
	}

	// Invalid/missing ids return HTML 404 on view/unlock and text 404 on raw.
	for _, path := range []string{"/p/bad!", "/p/doesnotexist"} {
		if w := apiReq(h, "GET", path, "", ""); w.Code != http.StatusNotFound || !strings.Contains(w.Header().Get("Content-Type"), "text/html") {
			t.Errorf("view %s = %d %q", path, w.Code, w.Header().Get("Content-Type"))
		}
	}
	if w := apiReq(h, "GET", "/p/bad!/raw", "", ""); w.Code != http.StatusNotFound {
		t.Errorf("raw invalid id = %d", w.Code)
	}
	if w := apiReq(h, "POST", "/p/doesnotexist/unlock", "", ""); w.Code != http.StatusNotFound || !strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		t.Errorf("unlock missing doc = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if w := apiReq(h, "GET", "/p/doesnotexist/unlock", "", ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET unlock = %d, want 405", w.Code)
	}

	// Public document: unlock form redirects straight to the doc.
	w = apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"public1","title":"Public","markdown":"# Public\n\nHello"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create public = %d %s", w.Code, w.Body.String())
	}
	uw := apiReq(h, "POST", "/p/public1/unlock", "", "")
	if uw.Code != http.StatusSeeOther || uw.Header().Get("Location") != "/p/public1" {
		t.Errorf("unlock public = %d location=%q", uw.Code, uw.Header().Get("Location"))
	}
	// Uppercase id resolves to the normalized lowercase id.
	if vw := apiReq(h, "GET", "/p/PUBLIC1", "", ""); vw.Code != http.StatusOK {
		t.Errorf("uppercase id view = %d", vw.Code)
	}

	// Protected document.
	w = apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"secret1","title":"Secret","markdown":"# Secret\n\nBody","password":"pw1"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create protected = %d %s", w.Code, w.Body.String())
	}
	stored, err := srv.store.Get("secret1")
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}

	locked := apiReq(h, "GET", "/p/secret1", "", "")
	if locked.Code != http.StatusUnauthorized || !strings.Contains(locked.Body.String(), `action="/p/secret1/unlock"`) {
		t.Errorf("locked view = %d body=%q", locked.Code, locked.Body.String())
	}
	rawLocked := apiReq(h, "GET", "/p/secret1/raw", "", "")
	if rawLocked.Code != http.StatusUnauthorized || strings.TrimSpace(rawLocked.Body.String()) != "password required" {
		t.Errorf("locked raw = %d %q", rawLocked.Code, rawLocked.Body.String())
	}

	// Malformed/tampered/expired cookies must not unlock.
	exp := now.Add(time.Hour).Unix()
	expiredSig := crypto.Sign([]byte(testSecret), cookiePayload(stored.ID, now.Add(-time.Hour).Unix(), stored.PasswordHash))
	badCookies := []string{
		"not-a-cookie",
		"notanumber.sig",
		"9999999999.%%%",
		"9999999999.wrongsig",
		formatCookie(now.Add(-time.Hour).Unix(), expiredSig),
		formatCookie(exp, crypto.Sign([]byte(testSecret), cookiePayload("other-doc", exp, stored.PasswordHash))),
	}
	for _, cv := range badCookies {
		req := httptest.NewRequest("GET", "/p/secret1", nil)
		req.AddCookie(&http.Cookie{Name: cookieName, Value: cv})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("cookie %q: status = %d, want 401", cv, rec.Code)
		}
	}

	unlock := func(remote, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/p/secret1/unlock", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Malformed form encoding and oversized submissions.
	if rec := unlock("203.0.113.1:1", "password=%zz"); rec.Code != http.StatusBadRequest {
		t.Errorf("malformed form = %d, want 400", rec.Code)
	}
	if rec := unlock("203.0.113.2:1", "password="+strings.Repeat("a", maxUnlockBody+10)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized unlock = %d, want 413", rec.Code)
	}
	// Empty and wrong passwords render the unlock form with an error.
	for _, pw := range []string{"", "wrong"} {
		rec := unlock("203.0.113.3:1", url.Values{"password": {pw}}.Encode())
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Incorrect password") {
			t.Errorf("unlock pw=%q = %d body=%q", pw, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
			t.Errorf("unlock pw=%q content-type = %q", pw, rec.Header().Get("Content-Type"))
		}
	}
	// Valid password sets a scoped cookie and redirects.
	rec := unlock("203.0.113.4:1", url.Values{"password": {"pw1"}}.Encode())
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/p/secret1" {
		t.Fatalf("valid unlock = %d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("got %d cookies, want 1", len(cookies))
	}
	sess := cookies[0]
	if sess.Name != cookieName || sess.Path != "/p/secret1" || !sess.HttpOnly || !sess.Secure || sess.SameSite != http.SameSiteLaxMode || sess.MaxAge != int(cookieTTL.Seconds()) {
		t.Errorf("unexpected session cookie: %+v", sess)
	}
	// Unlocked view renders and increments the view count.
	for wantViews := 1; wantViews <= 2; wantViews++ {
		req := httptest.NewRequest("GET", "/p/secret1", nil)
		req.AddCookie(sess)
		vw := httptest.NewRecorder()
		h.ServeHTTP(vw, req)
		if vw.Code != http.StatusOK {
			t.Fatalf("unlocked view %d = %d", wantViews, vw.Code)
		}
		text := "1 view"
		if wantViews > 1 {
			text = "2 views"
		}
		if !strings.Contains(vw.Body.String(), text) {
			t.Errorf("view %d body missing %q", wantViews, text)
		}
	}
	req := httptest.NewRequest("GET", "/p/secret1/raw", nil)
	req.AddCookie(sess)
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, req)
	if rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), "# Secret") {
		t.Errorf("unlocked raw = %d %q", rw.Code, rw.Body.String())
	}

	// Expired documents are gone from view, raw, and unlock.
	if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"short1","markdown":"x","ttl":"1h"}`); w.Code != http.StatusCreated {
		t.Fatalf("create short = %d", w.Code)
	}
	now = now.Add(2 * time.Hour)
	for _, path := range []string{"/p/short1", "/p/short1/raw"} {
		if w := apiReq(h, "GET", path, "", ""); w.Code != http.StatusNotFound {
			t.Errorf("expired %s = %d, want 404", path, w.Code)
		}
	}
	if w := apiReq(h, "POST", "/p/short1/unlock", "", ""); w.Code != http.StatusNotFound {
		t.Errorf("expired unlock = %d, want 404", w.Code)
	}
}

func formatCookie(exp int64, sig string) string {
	return strconv.FormatInt(exp, 10) + "." + sig
}

func TestManagementAPIEndpoints(t *testing.T) {
	auth := "Bearer " + testToken

	t.Run("no configured token", func(t *testing.T) {
		_, h := newTestServerWithConfig(t, time.Now, func(c *Config) { c.APIToken = "" })
		w := apiReq(h, "GET", "/api/v1/docs", "Bearer anything", "")
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "no API token configured") {
			t.Errorf("no-token GET = %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("create read list update", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		_, h := newTestServer(t, func() time.Time { return now })

		w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"My-Doc","title":"My Doc","markdown":"# My Doc\n\nHello","ttl":"2d"}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", w.Code, w.Body.String())
		}
		var created docFull
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
			t.Fatalf("create JSON: %v", err)
		}
		if created.ID != "my-doc" || created.Title != "My Doc" || created.URL != "https://md.example.com/p/my-doc" ||
			created.Protected || created.Markdown != "# My Doc\n\nHello" || created.ExpiresAt != now.AddDate(0, 0, 2).Unix() {
			t.Errorf("unexpected create response: %+v", created)
		}
		if !strings.Contains(w.Header().Get("Content-Type"), "application/json") || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("create headers content-type=%q cache=%q", w.Header().Get("Content-Type"), w.Header().Get("Cache-Control"))
		}

		// Minimal create has no title, expiry, or password.
		now = now.Add(time.Minute)
		w = apiReq(h, "POST", "/api/v1/docs", auth, `{"markdown":"bare"}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("minimal create = %d", w.Code)
		}
		var bare docFull
		_ = json.Unmarshal(w.Body.Bytes(), &bare)
		if bare.Title != "" || bare.ExpiresAt != 0 || bare.Protected {
			t.Errorf("unexpected minimal doc: %+v", bare)
		}

		// List returns both docs newest-first, metadata only.
		w = apiReq(h, "GET", "/api/v1/docs", auth, "")
		if w.Code != http.StatusOK {
			t.Fatalf("list = %d", w.Code)
		}
		var listed []docMeta
		if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
			t.Fatalf("list JSON: %v", err)
		}
		if len(listed) != 2 || listed[0].ID != bare.ID || listed[1].ID != "my-doc" {
			t.Errorf("unexpected list: %+v", listed)
		}

		// Get works with normalized case and includes markdown.
		w = apiReq(h, "GET", "/api/v1/docs/MY-DOC", auth, "")
		if w.Code != http.StatusOK {
			t.Fatalf("get = %d %s", w.Code, w.Body.String())
		}
		var got docFull
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if got.Markdown != "# My Doc\n\nHello" || got.ID != "my-doc" {
			t.Errorf("unexpected get: %+v", got)
		}
		if w := apiReq(h, "GET", "/api/v1/docs/missing", auth, ""); w.Code != http.StatusNotFound {
			t.Errorf("get missing = %d", w.Code)
		}
		if w := apiReq(h, "GET", "/api/v1/docs/bad%20id", auth, ""); w.Code != http.StatusNotFound {
			t.Errorf("get invalid = %d", w.Code)
		}

		// Partial updates: title, markdown, ttl (never resets expiry), password set/clear.
		updates := []struct {
			body  string
			check func(docFull) bool
		}{
			{`{"title":"Renamed"}`, func(d docFull) bool { return d.Title == "Renamed" && d.Markdown == "# My Doc\n\nHello" }},
			{`{"markdown":"# Renamed\n\nNew"}`, func(d docFull) bool { return d.Markdown == "# Renamed\n\nNew" }},
			{`{"ttl":"never"}`, func(d docFull) bool { return d.ExpiresAt == 0 }},
			{`{"ttl":"12h"}`, func(d docFull) bool { return d.ExpiresAt == now.Add(12*time.Hour).Unix() }},
			{`{"password":"pw1"}`, func(d docFull) bool { return d.Protected }},
			{`{"password":""}`, func(d docFull) bool { return !d.Protected }},
		}
		for _, tc := range updates {
			w := apiReq(h, "PUT", "/api/v1/docs/my-doc", auth, tc.body)
			if w.Code != http.StatusOK {
				t.Errorf("update %s = %d %s", tc.body, w.Code, w.Body.String())
				continue
			}
			var d docFull
			_ = json.Unmarshal(w.Body.Bytes(), &d)
			if !tc.check(d) {
				t.Errorf("update %s produced %+v", tc.body, d)
			}
		}

		// Validation and not-found errors.
		badCases := []struct {
			method, path, body string
			status             int
			msg                string
		}{
			{"POST", "/api/v1/docs", `{"markdown":"   "}`, 400, "markdown is required"},
			{"POST", "/api/v1/docs", `{"markdown":"x","title":"` + strings.Repeat("t", maxTitleLen+1) + `"}`, 400, "title is too long"},
			{"POST", "/api/v1/docs", `{"markdown":"x","id":"../x"}`, 400, "invalid id"},
			{"POST", "/api/v1/docs", `{"markdown":"x","id":"my-doc"}`, 409, "id already exists"},
			{"POST", "/api/v1/docs", `{"markdown":"x","ttl":"+30d"}`, 400, "invalid ttl"},
			{"POST", "/api/v1/docs", `{"markdown":"x","extra":1}`, 400, "invalid JSON body"},
			{"POST", "/api/v1/docs", `{"markdown":"x"}{"extra":1}`, 400, "invalid JSON body"},
			{"POST", "/api/v1/docs", `not-json`, 400, "invalid JSON body"},
			{"PUT", "/api/v1/docs/my-doc", `{"title":"` + strings.Repeat("t", maxTitleLen+1) + `"}`, 400, "title is too long"},
			{"PUT", "/api/v1/docs/my-doc", `{"markdown":"  "}`, 400, "markdown is required"},
			{"PUT", "/api/v1/docs/my-doc", `{"ttl":"0s"}`, 400, "invalid ttl"},
			{"PUT", "/api/v1/docs/my-doc", `{"bogus":1}`, 400, "invalid JSON body"},
			{"PUT", "/api/v1/docs/my-doc", `not-json`, 400, "invalid JSON body"},
			{"PUT", "/api/v1/docs/missing", `{"title":"x"}`, 404, "document not found"},
			{"PUT", "/api/v1/docs/bad%20id", `{"title":"x"}`, 404, "document not found"},
		}
		for _, tc := range badCases {
			w := apiReq(h, tc.method, tc.path, auth, tc.body)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.msg) {
				t.Errorf("%s %s body=%s: got %d %s, want %d containing %q", tc.method, tc.path, tc.body, w.Code, w.Body.String(), tc.status, tc.msg)
			}
		}
	})

	t.Run("delete and rotate", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		_, h := newTestServer(t, func() time.Time { return now })

		if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"del1","markdown":"bye"}`); w.Code != http.StatusCreated {
			t.Fatalf("create del1 = %d", w.Code)
		}
		if w := apiReq(h, "DELETE", "/api/v1/docs/del1", auth, ""); w.Code != http.StatusNoContent || w.Body.Len() != 0 {
			t.Errorf("delete = %d body=%q", w.Code, w.Body.String())
		}
		if w := apiReq(h, "GET", "/api/v1/docs/del1", auth, ""); w.Code != http.StatusNotFound {
			t.Errorf("get deleted = %d", w.Code)
		}
		for _, path := range []string{"/api/v1/docs/del1", "/api/v1/docs/bad%20id"} {
			if w := apiReq(h, "DELETE", path, auth, ""); w.Code != http.StatusNotFound {
				t.Errorf("delete %s = %d, want 404", path, w.Code)
			}
		}

		if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"rot1","title":"R","markdown":"# R\n\nBody"}`); w.Code != http.StatusCreated {
			t.Fatalf("create rot1 = %d", w.Code)
		}
		w := apiReq(h, "POST", "/api/v1/docs/rot1/rotate", auth, "")
		if w.Code != http.StatusOK {
			t.Fatalf("rotate = %d %s", w.Code, w.Body.String())
		}
		var rotated docFull
		_ = json.Unmarshal(w.Body.Bytes(), &rotated)
		if rotated.ID == "rot1" || rotated.ID == "" || rotated.Markdown != "# R\n\nBody" {
			t.Errorf("unexpected rotate result: %+v", rotated)
		}
		if w := apiReq(h, "GET", "/api/v1/docs/rot1", auth, ""); w.Code != http.StatusNotFound {
			t.Errorf("old id API = %d, want 404", w.Code)
		}
		if w := apiReq(h, "GET", "/p/rot1", "", ""); w.Code != http.StatusNotFound {
			t.Errorf("old id reader = %d, want 404", w.Code)
		}
		if w := apiReq(h, "GET", "/p/"+rotated.ID, "", ""); w.Code != http.StatusOK {
			t.Errorf("new id reader = %d, want 200", w.Code)
		}
		if w := apiReq(h, "POST", "/api/v1/docs/missing/rotate", auth, ""); w.Code != http.StatusNotFound {
			t.Errorf("rotate missing = %d", w.Code)
		}
		if w := apiReq(h, "POST", "/api/v1/docs/bad%20id/rotate", auth, ""); w.Code != http.StatusNotFound {
			t.Errorf("rotate invalid = %d", w.Code)
		}
	})

	t.Run("cleanup", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		_, h := newTestServer(t, func() time.Time { return now })

		if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"exp","markdown":"x","ttl":"1h"}`); w.Code != http.StatusCreated {
			t.Fatalf("create exp = %d", w.Code)
		}
		if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"keep","markdown":"y"}`); w.Code != http.StatusCreated {
			t.Fatalf("create keep = %d", w.Code)
		}
		now = now.Add(2 * time.Hour)
		if w := apiReq(h, "POST", "/api/v1/cleanup", auth, `{"expired":false}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"deleted":0`) {
			t.Errorf("cleanup no-op = %d %s", w.Code, w.Body.String())
		}
		if w := apiReq(h, "POST", "/api/v1/cleanup", auth, `{"expired":true}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"deleted":1`) {
			t.Errorf("cleanup expired = %d %s", w.Code, w.Body.String())
		}
		if w := apiReq(h, "GET", "/api/v1/docs/exp", auth, ""); w.Code != http.StatusNotFound {
			t.Errorf("expired doc survived cleanup: %d", w.Code)
		}
		now = now.AddDate(0, 0, 10)
		if w := apiReq(h, "POST", "/api/v1/cleanup", auth, `{"olderThanDays":5}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"deleted":1`) {
			t.Errorf("cleanup older = %d %s", w.Code, w.Body.String())
		}
		if w := apiReq(h, "GET", "/api/v1/docs/keep", auth, ""); w.Code != http.StatusNotFound {
			t.Errorf("old doc survived cleanup: %d", w.Code)
		}
		// Combined criteria delete the union of expired and old documents.
		if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"both1","markdown":"x","ttl":"1h"}`); w.Code != http.StatusCreated {
			t.Fatalf("create both1 = %d", w.Code)
		}
		if w := apiReq(h, "POST", "/api/v1/docs", auth, `{"id":"both2","markdown":"y"}`); w.Code != http.StatusCreated {
			t.Fatalf("create both2 = %d", w.Code)
		}
		now = now.AddDate(0, 0, 10)
		if w := apiReq(h, "POST", "/api/v1/cleanup", auth, `{"expired":true,"olderThanDays":5}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"deleted":2`) {
			t.Errorf("cleanup combined = %d %s", w.Code, w.Body.String())
		}
		for _, body := range []string{`not-json`, ``, `{"bogus":1}`} {
			if w := apiReq(h, "POST", "/api/v1/cleanup", auth, body); w.Code != http.StatusBadRequest {
				t.Errorf("cleanup body=%q = %d, want 400", body, w.Code)
			}
		}
	})
}

func TestHelpersAndLimiter(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	validTTLs := map[string]time.Time{
		"":      {},
		"never": {},
		"30d":   now.AddDate(0, 0, 30),
		"12h":   now.Add(12 * time.Hour),
		" 1H ":  now.Add(time.Hour),
	}
	for in, want := range validTTLs {
		got, err := parseTTL(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseTTL(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"+30d", "0d", "d", "99999d", "0s", "-1h", "abc"} {
		if _, err := parseTTL(in, now); err == nil || !strings.Contains(err.Error(), "invalid ttl") {
			t.Errorf("parseTTL(%q) error = %v, want invalid ttl", in, err)
		}
	}

	idCases := map[string]string{
		"abc":                                  "abc",
		"  ABC  ":                              "abc",
		"https://md.example.com/p/abc":         "abc",
		"https://md.example.com/p/abc/":        "abc",
		"https://md.example.com/p/abc/raw":     "abc",
		"https://md.example.com/p/abc?x=1#y":   "abc",
		"/p/abc":                               "abc",
		"https://md.example.com/not-a-doc-url": "https://md.example.com/not-a-doc-url",
	}
	for in, want := range idCases {
		if got := docIDFromInput(in); got != want {
			t.Errorf("docIDFromInput(%q) = %q, want %q", in, got, want)
		}
	}

	// writeAPIError maps apiErr status/message and hides internal errors.
	rr := httptest.NewRecorder()
	writeAPIError(rr, apiError(http.StatusConflict, "conflict"))
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "conflict") {
		t.Errorf("writeAPIError apiErr = %d %s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	writeAPIError(rr, errors.New("boom"))
	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "internal error") || strings.Contains(rr.Body.String(), "boom") {
		t.Errorf("writeAPIError generic = %d %s", rr.Code, rr.Body.String())
	}

	// Rate limiter windows, pruning, and bucket-map cleanup.
	clock := now
	limiter := newRateLimiter(time.Minute, func() time.Time { return clock })
	if !limiter.allow("a", 1) || limiter.allow("a", 1) {
		t.Fatal("rate limit did not reject second attempt within window")
	}
	clock = clock.Add(2 * time.Minute)
	if !limiter.allow("a", 1) {
		t.Fatal("rate limiter did not forget expired bucket")
	}
	clock = clock.Add(time.Second)
	for i := 0; i < 1025; i++ {
		limiter.allow("k"+strconv.Itoa(i), 5)
	}
	// Adding enough distinct keys triggers the >1024 bucket sweep; old keys stay usable.
	if !limiter.allow("fresh", 1) {
		t.Fatal("limiter rejected fresh key after sweep")
	}
	clock = clock.Add(2 * time.Minute)
	if !limiter.allow("after-sweep", 1) {
		t.Fatal("limiter rejected key after expired buckets were pruned")
	}
	if len(limiter.buckets) > 2 {
		t.Errorf("expired buckets were not pruned: %d buckets remain", len(limiter.buckets))
	}
	if got := pruneAfter([]time.Time{clock.Add(-2 * time.Minute), clock}, clock.Add(-time.Minute)); len(got) != 1 || !got[0].Equal(clock) {
		t.Errorf("pruneAfter = %v", got)
	}
}

// Package httpx wires the mdart HTTP surface: the public reader (with the
// optional password gate) and the bearer-token management API the CLI/skill uses.
package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/sethforprivacy/mdart/internal/crypto"
	"github.com/sethforprivacy/mdart/internal/page"
	"github.com/sethforprivacy/mdart/internal/render"
	"github.com/sethforprivacy/mdart/internal/store"
)

const (
	cookieName       = "mdart_sess"
	cookieTTL        = 24 * time.Hour
	maxUnlockBody    = 4 * 1024
	maxTitleLen      = 512
	maxTTLDays       = 36500
	defaultUnlockCap = 10
	defaultUnlockWin = 5 * time.Minute
	argonConcurrency = 2
	argonWaitTimeout = 5 * time.Second
	htmlCSP          = "default-src 'none'; script-src 'sha256-niuVO98moxSENO7J7wh3ZzmvcTapqieKogvVMFlhMSE='; style-src 'unsafe-inline'; img-src https: data:; media-src https:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
)

// Config controls a Server.
type Config struct {
	APIToken     string
	BaseURL      string
	CookieSecret []byte
	CookieSecure bool
	MaxBody      int64
	TrustProxy   bool          // trust X-Forwarded-For / X-Real-IP from a reverse proxy
	UnlockLimit  int           // max unlock attempts per window per (ip, doc); default 10
	UnlockWindow time.Duration // rate-limit window; default 5m
	Version      string        // build version, reported to MCP clients
	OIDC         *OIDCVerifier // optional JWT verifier for /mcp
	Now          func() time.Time
}

type Server struct {
	store      store.Store
	cfg        Config
	argonSem   chan struct{}
	limiter    *rateLimiter
	mcpHandler http.Handler
	metrics    *metrics
}

func New(st store.Store, cfg Config) *Server {
	if cfg.UnlockLimit <= 0 {
		cfg.UnlockLimit = defaultUnlockCap
	}
	if cfg.UnlockWindow <= 0 {
		cfg.UnlockWindow = defaultUnlockWin
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	srv := &Server{
		store:    st,
		cfg:      cfg,
		argonSem: make(chan struct{}, argonConcurrency),
		limiter:  newRateLimiter(cfg.UnlockWindow, cfg.Now),
		metrics:  newMetrics(),
	}
	srv.mcpHandler = srv.newMCPHandler()
	return srv
}

func (s *Server) now() time.Time { return s.cfg.Now() }

// statusRecorder captures the status code for the metrics middleware.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

// Unwrap keeps http.ResponseController (Flush, deadlines) working through the wrapper.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Handler builds the route mux wrapped with baseline security headers.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Public reader.
	mux.HandleFunc("GET /healthz", s.healthz)
	if s.cfg.OIDC != nil {
		md := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
			Resource:               strings.TrimRight(s.cfg.BaseURL, "/") + "/mcp",
			AuthorizationServers:   []string{s.cfg.OIDC.issuer},
			BearerMethodsSupported: []string{"header"},
			ResourceName:           "mdart",
		})
		// Clients that do not append the endpoint path look the metadata up at the bare prefix.
		mux.Handle("GET /.well-known/oauth-protected-resource/mcp", md)
		mux.Handle("GET /.well-known/oauth-protected-resource", md)
	}
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("GET /metrics", s.metricsHandler)
	mux.HandleFunc("GET /robots.txt", s.robots)
	mux.HandleFunc("GET /{$}", s.landing)
	mux.HandleFunc("GET /p/{id}", s.view)
	mux.HandleFunc("GET /p/{id}/raw", s.raw)
	mux.HandleFunc("GET /p/{id}/text", s.text)
	mux.HandleFunc("POST /p/{id}/unlock", s.unlock)

	// Management API (bearer token).
	mux.HandleFunc("GET /api/v1/docs", s.list)
	mux.HandleFunc("POST /api/v1/docs", s.create)
	mux.HandleFunc("GET /api/v1/docs/{id}", s.get)
	mux.HandleFunc("PUT /api/v1/docs/{id}", s.update)
	mux.HandleFunc("DELETE /api/v1/docs/{id}", s.delete)
	mux.HandleFunc("GET /api/v1/docs/{id}/text", s.apiText)
	mux.HandleFunc("GET /api/v1/docs/{id}/versions", s.listVersions)
	mux.HandleFunc("GET /api/v1/docs/{id}/versions/{version}", s.getVersion)
	mux.HandleFunc("POST /api/v1/docs/{id}/restore", s.restore)
	mux.HandleFunc("POST /api/v1/docs/{id}/rotate", s.rotate)
	mux.HandleFunc("POST /api/v1/cleanup", s.cleanup)

	// MCP server (bearer token), same management surface for agents.
	mux.Handle("/mcp", s.mcpHandler)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Permissions-Policy", "interest-cohort=(), camera=(), microphone=(), geolocation=()")
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		start := time.Now()
		mux.ServeHTTP(rec, r)
		s.metrics.observe(r.Method, rec.code, time.Since(start))
	})
}

// ── helpers ────────────────────────────────────────────────────────────────

func (s *Server) auth(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.APIToken == "" {
		jsonErr(w, http.StatusInternalServerError, "server has no API token configured")
		return false
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !crypto.EqualSecret(tok, s.cfg.APIToken) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		jsonErr(w, http.StatusUnauthorized, "unauthorized")
		return false
	}
	return true
}

func cookiePayload(id string, exp int64, pwHash string) string {
	return fmt.Sprintf("p:%s:%d:%s", id, exp, crypto.Fingerprint(pwHash))
}

func (s *Server) cookieOK(r *http.Request, d store.Doc) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	expStr, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || s.now().Unix() >= exp {
		return false
	}
	return crypto.Verify(s.cfg.CookieSecret, cookiePayload(d.ID, exp, d.PasswordHash), sig)
}

func (s *Server) setCookie(w http.ResponseWriter, d store.Doc) {
	exp := s.now().Add(cookieTTL).Unix()
	sig := crypto.Sign(s.cfg.CookieSecret, cookiePayload(d.ID, exp, d.PasswordHash))
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    fmt.Sprintf("%d.%s", exp, sig),
		Path:     "/p/" + d.ID,
		HttpOnly: true,
		Secure:   s.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(cookieTTL.Seconds()),
	})
}

// loadValid fetches a doc and treats invalid/missing/expired alike as not found.
func (s *Server) loadValid(id string) (store.Doc, bool) {
	id = crypto.NormalizeID(id)
	if !crypto.ValidID(id) {
		return store.Doc{}, false
	}
	d, err := s.store.Get(id)
	if err != nil || d.Expired(s.now()) {
		return store.Doc{}, false
	}
	return d, true
}

func writeHTML(w http.ResponseWriter, code int, body []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", htmlCSP)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func htmlErr(w http.ResponseWriter, code int, title, msg string) {
	body, err := page.RenderError(page.ErrorData{Title: title, Message: msg})
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, msg, code)
		return
	}
	writeHTML(w, code, body)
}

// ── public reader ──────────────────────────────────────────────────────────

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprint(w, `{"ok":true}`)
}

// readyz reports whether the store is reachable, unlike healthz (process only).
// Ping has no deadline; the probe's own timeout is the bound.
func (s *Server) readyz(w http.ResponseWriter, _ *http.Request) {
	if err := s.store.Ping(); err != nil {
		jsonOut(w, http.StatusServiceUnavailable, map[string]any{"ok": false})
		return
	}
	jsonOut(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) metricsHandler(w http.ResponseWriter, _ *http.Request) {
	docs, err := s.store.Count()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	s.metrics.render(w, docs, err == nil)
}

func (s *Server) robots(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprint(w, "User-agent: *\nDisallow: /\n")
}

func (s *Server) landing(w http.ResponseWriter, _ *http.Request) {
	body := `<!DOCTYPE html><html lang="en"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<meta name="robots" content="noindex, nofollow, noarchive"><title>mdart</title>` +
		`<style>:root{--bg:#fff;--fg:#444}@media(prefers-color-scheme:dark){:root{--bg:#0d1117;--fg:#8b949e}}` +
		`body{background:var(--bg);color:var(--fg);font:16px/1.6 system-ui,-apple-system,sans-serif;max-width:40rem;margin:4rem auto;padding:0 1rem}` +
		`h1{font-size:1.3rem}</style></head>` +
		`<body><h1>mdart</h1>` +
		`<p>This instance publishes markdown documents at unguessable links. ` +
		`Ask the owner for a document URL.</p></body></html>`
	writeHTML(w, http.StatusOK, []byte(body))
}

func (s *Server) view(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadValid(r.PathValue("id"))
	if !ok {
		htmlErr(w, http.StatusNotFound, "Document not found", "This link may have expired or been removed.")
		return
	}
	if d.Protected() && !s.cookieOK(r, d) {
		body, err := page.RenderUnlock(page.UnlockData{Action: "/p/" + d.ID + "/unlock"})
		if err != nil {
			htmlErr(w, http.StatusInternalServerError, "Render failed", "Unable to render unlock page.")
			return
		}
		writeHTML(w, http.StatusUnauthorized, body)
		return
	}
	s.metrics.countView()
	s.store.Touch(d.ID)
	src := render.StripMatchingLeadingH1(d.Markdown, d.Title)
	html, err := render.ToHTML(src)
	if err != nil {
		htmlErr(w, http.StatusInternalServerError, "Render failed", "Unable to render document.")
		return
	}
	meta := time.Unix(d.CreatedAt, 0).UTC().Format("January 2, 2006")
	body, err := page.RenderPage(page.PageData{
		Title:   d.Title,
		Meta:    meta,
		Body:    template.HTML(html),
		RawURL:  "/p/" + d.ID + "/raw",
		TextURL: "/p/" + d.ID + "/text",
		Views:   d.ViewCount + 1,
	})
	if err != nil {
		htmlErr(w, http.StatusInternalServerError, "Render failed", "Unable to render document.")
		return
	}
	writeHTML(w, http.StatusOK, body)
}

// requirePublicFile loads a document for a public file endpoint
// (raw Markdown or plain text), enforcing expiry and the password gate.
func (s *Server) requirePublicFile(w http.ResponseWriter, r *http.Request) (store.Doc, bool) {
	d, ok := s.loadValid(r.PathValue("id"))
	if !ok {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "document not found", http.StatusNotFound)
		return store.Doc{}, false
	}
	if d.Protected() && !s.cookieOK(r, d) {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "password required", http.StatusUnauthorized)
		return store.Doc{}, false
	}
	return d, true
}

func downloadRequested(r *http.Request) bool {
	q := strings.ToLower(r.URL.Query().Get("download"))
	return q == "1" || q == "true" || q == "yes"
}

func setDownload(w http.ResponseWriter, title, id, ext string) {
	if cd := mime.FormatMediaType("attachment", map[string]string{
		"filename": downloadFilename(title, id, ext),
	}); cd != "" {
		w.Header().Set("Content-Disposition", cd)
	}
}

func downloadFilename(title, id, ext string) string {
	name := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '"' || r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(title))
	name = strings.TrimSpace(name)
	if rs := []rune(name); len(rs) > 80 {
		name = string(rs[:80])
	}
	if name == "" {
		name = id
	}
	return name + "." + ext
}

func (s *Server) raw(w http.ResponseWriter, r *http.Request) {
	d, ok := s.requirePublicFile(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if downloadRequested(r) {
		setDownload(w, d.Title, d.ID, "md")
	}
	_, _ = fmt.Fprint(w, d.Markdown)
}

func (s *Server) text(w http.ResponseWriter, r *http.Request) {
	d, ok := s.requirePublicFile(w, r)
	if !ok {
		return
	}
	body, err := render.ToText(d.Markdown)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "render failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if downloadRequested(r) {
		setDownload(w, d.Title, d.ID, "txt")
	}
	_, _ = fmt.Fprint(w, body)
}

func (s *Server) unlock(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadValid(r.PathValue("id"))
	if !ok {
		htmlErr(w, http.StatusNotFound, "Document not found", "This link may have expired or been removed.")
		return
	}
	if !d.Protected() {
		http.Redirect(w, r, "/p/"+d.ID, http.StatusSeeOther)
		return
	}
	if !s.allowUnlock(r, d.ID) {
		s.metrics.countUnlock("limited")
		w.Header().Set("Retry-After", strconv.Itoa(int(s.cfg.UnlockWindow.Seconds())))
		htmlErr(w, http.StatusTooManyRequests, "Too many attempts", "Please wait a few minutes before trying again.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUnlockBody)
	if err := r.ParseForm(); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			htmlErr(w, http.StatusRequestEntityTooLarge, "Request too large", "Password submission is too large.")
			return
		}
		htmlErr(w, http.StatusBadRequest, "Bad request", "Invalid form submission.")
		return
	}
	pw := r.PostFormValue("password")
	if pw == "" {
		s.metrics.countUnlock("bad")
		body, _ := page.RenderUnlock(page.UnlockData{Action: "/p/" + d.ID + "/unlock", Error: true})
		writeHTML(w, http.StatusUnauthorized, body)
		return
	}

	// Bound concurrent Argon2id calls (64 MiB each) to prevent OOM DoS.
	timer := time.NewTimer(argonWaitTimeout)
	defer timer.Stop()
	select {
	case s.argonSem <- struct{}{}:
		defer func() { <-s.argonSem }()
	case <-r.Context().Done():
		return
	case <-timer.C:
		htmlErr(w, http.StatusServiceUnavailable, "Server busy", "Please try unlocking again in a moment.")
		return
	}

	if !crypto.VerifyPassword(d.PasswordHash, pw) {
		s.metrics.countUnlock("bad")
		body, _ := page.RenderUnlock(page.UnlockData{Action: "/p/" + d.ID + "/unlock", Error: true})
		writeHTML(w, http.StatusUnauthorized, body)
		return
	}
	s.setCookie(w, d)
	s.metrics.countUnlock("ok")
	http.Redirect(w, r, "/p/"+d.ID, http.StatusSeeOther)
}

func (s *Server) allowUnlock(r *http.Request, docID string) bool {
	ip := s.clientIP(r)
	if !s.limiter.allow("ip:"+ip+"|"+docID, s.cfg.UnlockLimit) {
		return false
	}
	return s.limiter.allow("doc:"+docID, s.cfg.UnlockLimit*3)
}

// clientIP returns the address used to key the unlock rate limiter. When
// TrustProxy is enabled, the rightmost X-Forwarded-For entry (appended by the
// nearest reverse proxy) is used, falling back to X-Real-IP and then the
// direct peer address. The rightmost entry is used so client-supplied leading
// values cannot spoof the bucket; these are the headers set by Traefik, Caddy,
// nginx, HAProxy and most cloud load balancers.
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if ip := forwardedClientIP(r); ip != "" {
			return ip
		}
	}
	return remoteIP(r.RemoteAddr)
}

func remoteIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}
	return host
}

func forwardedClientIP(r *http.Request) string {
	// Multiple X-Forwarded-For headers are equivalent to one comma-joined list.
	// Take the rightmost non-empty entry only; if it is invalid, fall back
	// rather than trusting a potentially spoofed value further left.
	if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
		parts := strings.Split(strings.Join(vals, ","), ",")
		for i := len(parts) - 1; i >= 0; i-- {
			seg := strings.TrimSpace(parts[i])
			if seg == "" {
				continue
			}
			if ip := parseIP(seg); ip != "" {
				return ip
			}
			break // rightmost value is malformed: do not trust values further left
		}
	}
	if ip := parseIP(r.Header.Get("X-Real-IP")); ip != "" {
		return ip
	}
	return ""
}

// parseIP accepts bare, bracketed and host:port IP values (IPv4 or IPv6).
func parseIP(raw string) string {
	s := strings.TrimSpace(strings.Trim(raw, `"`))
	if s == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	s = strings.TrimPrefix(strings.TrimSuffix(s, "]"), "[")
	if ip := net.ParseIP(s); ip != nil {
		return ip.String()
	}
	return ""
}

// ── management API ─────────────────────────────────────────────────────────

type docMeta struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	URL       string `json:"url"`
	Version   int64  `json:"version"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
	ExpiresAt int64  `json:"expiresAt"`
	ViewCount int    `json:"viewCount"`
	Protected bool   `json:"protected"`
}

type revisionMeta struct {
	Version   int64  `json:"version"`
	Title     string `json:"title"`
	CreatedAt int64  `json:"createdAt"`
}

type revisionFull struct {
	Version   int64  `json:"version"`
	Title     string `json:"title"`
	Markdown  string `json:"markdown"`
	CreatedAt int64  `json:"createdAt"`
}

type restoreReq struct {
	Version int64 `json:"version"`
}

type docFull struct {
	docMeta
	Markdown string `json:"markdown"`
}

func metaOf(d store.Doc, baseURL string) docMeta {
	return docMeta{
		ID: d.ID, Title: d.Title, URL: strings.TrimRight(baseURL, "/") + "/p/" + d.ID,
		Version:   d.Version,
		CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt, ExpiresAt: d.ExpiresAt,
		ViewCount: d.ViewCount, Protected: d.Protected(),
	}
}

type createReq struct {
	Title    string `json:"title"`
	Markdown string `json:"markdown"`
	Password string `json:"password"`
	ID       string `json:"id"`
	TTL      string `json:"ttl"`
}

type updateReq struct {
	Title       *string `json:"title"`
	Markdown    *string `json:"markdown"`
	Password    *string `json:"password"`
	TTL         *string `json:"ttl"`
	BaseVersion *int64  `json:"baseVersion"`
}

type cleanupReq struct {
	Expired       bool `json:"expired"`
	OlderThanDays int  `json:"olderThanDays"`
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	out, err := s.listDocs()
	if err != nil {
		writeAPIError(w, err)
		return
	}
	jsonOut(w, http.StatusOK, out)
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	var req createReq
	if code, err := s.readJSON(w, r, &req); err != nil {
		jsonErr(w, code, err.Error())
		return
	}
	d, err := s.createDoc(req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	jsonOut(w, http.StatusCreated, docFull{metaOf(d, s.cfg.BaseURL), d.Markdown})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	d, err := s.getDoc(r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	jsonOut(w, http.StatusOK, docFull{metaOf(d, s.cfg.BaseURL), d.Markdown})
}

func (s *Server) update(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	var req updateReq
	if code, err := s.readJSON(w, r, &req); err != nil {
		jsonErr(w, code, err.Error())
		return
	}
	d, err := s.updateDoc(r.PathValue("id"), req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	jsonOut(w, http.StatusOK, docFull{metaOf(d, s.cfg.BaseURL), d.Markdown})
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	if err := s.deleteDoc(r.PathValue("id")); err != nil {
		writeAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiText(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	d, err := s.getDoc(r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	body, err := render.ToText(d.Markdown)
	if err != nil {
		writeAPIError(w, apiError(http.StatusInternalServerError, "render failed"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if downloadRequested(r) {
		setDownload(w, d.Title, d.ID, "txt")
	}
	_, _ = fmt.Fprint(w, body)
}

func (s *Server) listVersions(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	revs, err := s.listRevisions(r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	out := make([]revisionMeta, 0, len(revs))
	for _, rev := range revs {
		out = append(out, revisionMeta{Version: rev.Version, Title: rev.Title, CreatedAt: rev.CreatedAt})
	}
	jsonOut(w, http.StatusOK, out)
}

func (s *Server) getVersion(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	n, err := strconv.ParseInt(r.PathValue("version"), 10, 64)
	if err != nil || n <= 0 {
		jsonErr(w, http.StatusBadRequest, "invalid version")
		return
	}
	_, rev, err := s.getDocRevision(r.PathValue("id"), n)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	jsonOut(w, http.StatusOK, revisionFull{
		Version: rev.Version, Title: rev.Title, Markdown: rev.Markdown, CreatedAt: rev.CreatedAt,
	})
}

func (s *Server) restore(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	var req restoreReq
	if code, err := s.readJSON(w, r, &req); err != nil {
		jsonErr(w, code, err.Error())
		return
	}
	d, err := s.restoreDoc(r.PathValue("id"), req.Version)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	jsonOut(w, http.StatusOK, docFull{metaOf(d, s.cfg.BaseURL), d.Markdown})
}

func (s *Server) rotate(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	d, err := s.rotateDoc(r.PathValue("id"))
	if err != nil {
		writeAPIError(w, err)
		return
	}
	jsonOut(w, http.StatusOK, docFull{metaOf(d, s.cfg.BaseURL), d.Markdown})
}

func (s *Server) cleanup(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	var req cleanupReq
	if code, err := s.readJSON(w, r, &req); err != nil {
		jsonErr(w, code, err.Error())
		return
	}
	deleted, err := s.cleanupDocs(req)
	if err != nil {
		writeAPIError(w, err)
		return
	}
	jsonOut(w, http.StatusOK, map[string]any{"deleted": deleted})
}

// ── plumbing ───────────────────────────────────────────────────────────────

func (s *Server) readJSON(w http.ResponseWriter, r *http.Request, v any) (int, error) {
	if s.cfg.MaxBody > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBody)
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return http.StatusRequestEntityTooLarge, errors.New("request body too large")
		}
		return http.StatusBadRequest, errors.New("invalid JSON body")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return http.StatusBadRequest, errors.New("invalid JSON body")
	}
	return 0, nil
}

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, msg string) {
	jsonOut(w, code, map[string]string{"error": msg})
}

// parseTTL converts "never"/""/"30d"/"12h" into an expiry time.
func parseTTL(ttl string, now time.Time) (time.Time, error) {
	ttl = strings.TrimSpace(strings.ToLower(ttl))
	if ttl == "" || ttl == "never" {
		return time.Time{}, nil
	}
	if strings.HasSuffix(ttl, "d") {
		raw := strings.TrimSuffix(ttl, "d")
		if raw == "" || raw[0] < '0' || raw[0] > '9' {
			return time.Time{}, errors.New("invalid ttl (use e.g. 30d or 12h)")
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 || n > maxTTLDays {
			return time.Time{}, errors.New("invalid ttl (use e.g. 30d or 12h)")
		}
		return now.AddDate(0, 0, n), nil
	}
	dur, err := time.ParseDuration(ttl)
	if err != nil || dur <= 0 {
		return time.Time{}, errors.New("invalid ttl (use e.g. 30d or 12h)")
	}
	return now.Add(dur), nil
}

// ── unlock rate limiter ────────────────────────────────────────────────────

type rateLimiter struct {
	mu      sync.Mutex
	window  time.Duration
	now     func() time.Time
	buckets map[string][]time.Time
}

func newRateLimiter(window time.Duration, now func() time.Time) *rateLimiter {
	return &rateLimiter{
		window:  window,
		now:     now,
		buckets: make(map[string][]time.Time),
	}
}

func (l *rateLimiter) allow(key string, limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	cutoff := now.Add(-l.window)

	if len(l.buckets) > 1024 {
		for k, times := range l.buckets {
			kept := pruneAfter(times, cutoff)
			if len(kept) == 0 {
				delete(l.buckets, k)
			} else {
				l.buckets[k] = kept
			}
		}
	}

	times := pruneAfter(l.buckets[key], cutoff)
	if len(times) >= limit {
		l.buckets[key] = times
		return false
	}
	l.buckets[key] = append(times, now)
	return true
}

func pruneAfter(times []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(times) && !times[i].After(cutoff) {
		i++
	}
	if i == 0 {
		return times
	}
	if i == len(times) {
		return nil
	}
	return append([]time.Time(nil), times[i:]...)
}

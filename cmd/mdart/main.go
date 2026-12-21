// Command mdart is the mdart CLI: it runs the server (`serve`), probes its
// health (`health`), and drives the management API for everything else
// (publish/list/get/update/delete/password/rotate/cleanup). Client subcommands
// talk to a running server over HTTP using MDART_URL + MDART_TOKEN (from the
// environment or ~/.config/mdart/env).
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/sethforprivacy/mdart/internal/httpx"
	"github.com/sethforprivacy/mdart/internal/render"
	"github.com/sethforprivacy/mdart/internal/store"
)

var version = "dev"

// resolveVersion keeps ldflags-injected versions and falls back to the module
// version for `go install ...@vX.Y.Z` builds, where ldflags are not set.
func resolveVersion(current string) string {
	if current != "" && current != "dev" {
		return current
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return current
}

func init() { version = resolveVersion(version) }

const minSecretLen = 32

const usageText = `mdart — minimal markdown publishing with unguessable links

Usage:
  mdart serve      run the server (reader + management API)
  mdart health     check a running server's /healthz endpoint (-ready: /readyz)
  mdart publish    publish a markdown file (or '-' for stdin) -> unguessable URL
  mdart list       list published documents
  mdart get <id>   show a document (metadata, --content for markdown, --version N)
  mdart versions <id>  list a document's immutable versions
  mdart restore <id> <version>  restore an old version as a new head version
  mdart export     export a document as markdown or text
  mdart update     update a document's content/metadata
  mdart delete     delete a document
  mdart password   set or clear a document's password gate
  mdart rotate     give a document a new unguessable id
  mdart cleanup    delete expired / old documents
  mdart version    print version

Client commands read MDART_URL and MDART_TOKEN from the environment,
falling back to ~/.config/mdart/env. Commands that take <id> also accept
a full /p/<id> URL. Run 'mdart <cmd> -h' for per-command flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usageText)
		os.Exit(2)
	}
	cmd, rest := os.Args[1], os.Args[2:]
	switch cmd {
	case "serve":
		serve(rest)
	case "health":
		health(rest)
	case "publish":
		publish(rest)
	case "list":
		list(rest)
	case "get":
		get(rest)
	case "versions":
		versions(rest)
	case "restore":
		restore(rest)
	case "export":
		exportDoc(rest)
	case "update":
		update(rest)
	case "delete":
		deleteDoc(rest)
	case "password":
		password(rest)
	case "rotate":
		rotate(rest)
	case "cleanup":
		cleanup(rest)
	case "version", "-v", "--version":
		fmt.Println("mdart", version)
	case "help", "-h", "--help":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		fmt.Print(usageText)
		os.Exit(2)
	}
}

// ── serve & health ─────────────────────────────────────────────────────────

func serve(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", env("MDART_ADDR", ":8080"), "listen address")
	dbPath := fs.String("db", env("MDART_DB", "mdart.db"), "sqlite database path (ignored with -db-backend=postgres)")
	dbBackend := fs.String("db-backend", env("MDART_DB_BACKEND", ""), "store backend: sqlite (default) or postgres")
	databaseURL := fs.String("database-url", env("MDART_DATABASE_URL", ""), "postgres DSN (env only is safer: flags show in ps)")
	apiToken := fs.String("token", env("MDART_API_TOKEN", ""), "management API bearer token (required, >=32 chars)")
	baseURL := fs.String("base-url", env("MDART_BASE_URL", ""), "public base URL used in generated links")
	cookieSecret := fs.String("cookie-secret", env("MDART_COOKIE_SECRET", ""), "HMAC secret for unlock cookies (required, >=32 chars)")
	cookieSecure := fs.Bool("cookie-secure", envBool("MDART_COOKIE_SECURE", true), "mark unlock cookie Secure (disable for local http)")
	trustProxy := fs.Bool("trust-proxy", envBool("MDART_TRUST_PROXY", false), "trust X-Forwarded-For / X-Real-IP client IPs from a reverse proxy")
	maxMB := fs.Int("max-mb", 5, "max management API request body size in MiB")
	sweepInterval := fs.Duration("sweep-interval", envDuration("MDART_SWEEP_INTERVAL", time.Hour), "background expired-document sweep interval (0 disables)")
	oidcIssuer := fs.String("oidc-issuer", env("MDART_OIDC_ISSUER", ""), "OIDC issuer URL; enables JWT access tokens on /mcp")
	oidcAudience := fs.String("oidc-audience", env("MDART_OIDC_AUDIENCE", ""), "comma-separated accepted token audiences (default: <base-url>/mcp)")
	_ = fs.Parse(args)

	// With OIDC the static token is optional; without it /mcp is JWT-only and
	// the REST API/CLI answer "no API token configured". A static token that is
	// set must always meet the minimum length.
	if err := validateTokenConfig(*apiToken, *oidcIssuer); err != nil {
		fail("serve: " + err.Error())
	}
	if len(*cookieSecret) < minSecretLen {
		fail(fmt.Sprintf("serve: MDART_COOKIE_SECRET must be at least %d characters (generate with: openssl rand -hex 32)", minSecretLen))
	}
	if strings.TrimSpace(*baseURL) == "" {
		fail("serve: MDART_BASE_URL is required (e.g. https://md.example.com)")
	}
	st, err := store.Open(store.Config{Backend: *dbBackend, DBPath: *dbPath, DatabaseURL: *databaseURL})
	if err != nil {
		fail(err)
	}
	defer st.Close()

	var oidcVerifier *httpx.OIDCVerifier
	oidcDesc := ""
	if strings.TrimSpace(*oidcIssuer) != "" {
		auds := oidcAudiences(*oidcAudience, *baseURL)
		if len(auds) == 0 {
			fail("serve: MDART_OIDC_AUDIENCE lists no values")
		}
		verifier, err := httpx.NewOIDCVerifier(context.Background(), *oidcIssuer, auds)
		if err != nil {
			fail(err)
		}
		oidcVerifier = verifier
		oidcDesc = " oidc=" + *oidcIssuer
	}

	srv := httpx.New(st, httpx.Config{
		APIToken:     *apiToken,
		BaseURL:      *baseURL,
		Version:      version,
		OIDC:         oidcVerifier,
		CookieSecret: []byte(*cookieSecret),
		CookieSecure: *cookieSecure,
		TrustProxy:   *trustProxy,
		MaxBody:      int64(*maxMB) * 1024 * 1024,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *sweepInterval > 0 {
		go runSweeper(ctx, st, *sweepInterval)
	}

	server := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	errCh := make(chan error, 1)
	go func() {
		backend := "sqlite " + *dbPath
		if strings.EqualFold(strings.TrimSpace(*dbBackend), "postgres") {
			backend = "postgres"
		}
		fmt.Fprintf(os.Stderr, "mdart %s listening on %s (store=%s%s)\n", version, *addr, backend, oidcDesc)
		errCh <- server.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fail(err)
		}
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "mdart shutting down...")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutCtx); err != nil {
			fail(err)
		}
	}
}

func runSweeper(ctx context.Context, st store.Store, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			n, err := st.DeleteExpired(now)
			if err != nil {
				fmt.Fprintf(os.Stderr, "mdart: expired sweep failed: %v\n", err)
			} else if n > 0 {
				fmt.Fprintf(os.Stderr, "mdart: swept %d expired document(s)\n", n)
			}
		}
	}
}

func health(args []string) {
	fs := flag.NewFlagSet("health", flag.ExitOnError)
	ready := fs.Bool("ready", false, "probe /readyz (store reachable) instead of /healthz")
	target := fs.String("url", "", "health URL to probe (default: derived from MDART_ADDR)")
	_ = fs.Parse(args)
	if *target == "" {
		*target = defaultHealthURL(env("MDART_ADDR", ":8080"), *ready)
	}
	if err := probe(*target); err != nil {
		fail(err)
	}
}

func probe(target string) error {
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %d", target, resp.StatusCode)
	}
	return nil
}

func defaultHealthURL(addr string, ready bool) string {
	path := "/healthz"
	if ready {
		path = "/readyz"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return "http://127.0.0.1:8080" + path
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + path
}

// ── client commands ────────────────────────────────────────────────────────

func publish(args []string) {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	title := fs.String("title", "", "document title (default: first H1 heading or file name)")
	password := fs.String("password", "", "optional password gate (or set MDART_DOC_PASSWORD)")
	pwStdin := fs.Bool("password-stdin", false, "read password gate from stdin")
	ttl := fs.String("ttl", "", "expiry: e.g. 30d, 12h, or never")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fail("usage: mdart publish [--title T] [--password P | --password-stdin] [--ttl 30d] <file.md | ->")
	}
	if *password != "" && *pwStdin {
		fail("cannot combine --password and --password-stdin")
	}
	path := fs.Arg(0)
	if path == "-" && *pwStdin {
		fail("cannot read both markdown ('-') and --password-stdin from stdin")
	}
	src := readInput(path)
	t := *title
	if t == "" {
		if h1 := render.ExtractTitle(src); h1 != "" {
			t = h1
		} else if path != "-" {
			t = titleFromPath(path)
		} else {
			t = "Untitled"
		}
	}
	pw := *password
	if *pwStdin {
		pw = readPasswordStdin()
	} else if pw == "" {
		pw = os.Getenv("MDART_DOC_PASSWORD")
	}
	body := map[string]any{"title": t, "markdown": src}
	if pw != "" {
		body["password"] = pw
	}
	if *ttl != "" {
		body["ttl"] = *ttl
	}
	data, code, err := call("POST", "/api/v1/docs", body)
	if err != nil {
		fail(err)
	}
	d := mustDoc(data, code)
	fmt.Printf("%s\n", d.URL)
	fmt.Printf("  id=%s  protected=%v\n", d.ID, d.Protected)
}

func list(args []string) {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	_ = fs.Parse(args)
	data, code, err := call("GET", "/api/v1/docs", nil)
	if err != nil {
		fail(err)
	}
	requireStatus(code, 200, data)
	var docs []docResp
	unmarshal(data, &docs)
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTITLE\tPROTECTED\tVIEWS\tCREATED\tEXPIRES")
	for _, d := range docs {
		fmt.Fprintf(tw, "%s\t%s\t%v\t%d\t%s\t%s\n",
			d.ID, d.Title, d.Protected, d.ViewCount,
			ftime(d.CreatedAt), ftime(d.ExpiresAt))
	}
	_ = tw.Flush()
}

func get(args []string) {
	fs := flag.NewFlagSet("get", flag.ExitOnError)
	content := fs.Bool("content", false, "include the markdown source")
	version := fs.Int64("version", 0, "read a historical version instead of the head (use with --content)")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fail("usage: mdart get [--content] [--version N] <id|url>")
	}
	if *version < 0 {
		fail("version must be positive")
	}
	id := extractID(fs.Arg(0))
	data, code, err := call("GET", "/api/v1/docs/"+url.PathEscape(id), nil)
	if err != nil {
		fail(err)
	}
	requireStatus(code, 200, data)
	var d docResp
	unmarshal(data, &d)
	title, markdown, shownVersion := d.Title, d.Markdown, d.Version
	if *version > 0 {
		rdata, rcode, err := call("GET", "/api/v1/docs/"+url.PathEscape(id)+"/versions/"+strconv.FormatInt(*version, 10), nil)
		if err != nil {
			fail(err)
		}
		requireStatus(rcode, 200, rdata)
		var rev revisionResp
		unmarshal(rdata, &rev)
		title, markdown, shownVersion = rev.Title, rev.Markdown, rev.Version
	}
	fmt.Printf("id:        %s\n", d.ID)
	fmt.Printf("title:     %s\n", title)
	fmt.Printf("url:       %s\n", d.URL)
	fmt.Printf("version:   %d\n", shownVersion)
	fmt.Printf("protected: %v\n", d.Protected)
	fmt.Printf("views:     %d\n", d.ViewCount)
	fmt.Printf("created:   %s\n", ftime(d.CreatedAt))
	fmt.Printf("expires:   %s\n", ftime(d.ExpiresAt))
	if *content {
		fmt.Printf("\n%s\n", markdown)
	}
}

func versions(args []string) {
	fs := flag.NewFlagSet("versions", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fail("usage: mdart versions <id|url>")
	}
	id := extractID(fs.Arg(0))
	data, code, err := call("GET", "/api/v1/docs/"+url.PathEscape(id)+"/versions", nil)
	if err != nil {
		fail(err)
	}
	requireStatus(code, 200, data)
	var revs []revisionResp
	unmarshal(data, &revs)
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "VERSION\tCREATED\tTITLE")
	for _, r := range revs {
		fmt.Fprintf(tw, "%d\t%s\t%s\n", r.Version, ftime(r.CreatedAt), r.Title)
	}
	_ = tw.Flush()
}

func restore(args []string) {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() < 2 {
		fail("usage: mdart restore <id|url> <version>")
	}
	id := extractID(fs.Arg(0))
	ver, err := strconv.ParseInt(fs.Arg(1), 10, 64)
	if err != nil || ver <= 0 {
		fail("version must be a positive integer")
	}
	data, code, err := call("POST", "/api/v1/docs/"+url.PathEscape(id)+"/restore", map[string]any{"version": ver})
	if err != nil {
		fail(err)
	}
	d := mustDoc(data, code)
	fmt.Printf("restored %s to version %d (now version %d)\n", d.URL, ver, d.Version)
}

func exportDoc(args []string) {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	format := fs.String("format", "md", "export format: md or txt")
	out := fs.String("o", "", "write to FILE instead of stdout")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fail("usage: mdart export [--format md|txt] [-o FILE] <id|url>")
	}
	id := extractID(fs.Arg(0))
	var content string
	switch strings.ToLower(*format) {
	case "md", "markdown":
		data, code, err := call("GET", "/api/v1/docs/"+url.PathEscape(id), nil)
		if err != nil {
			fail(err)
		}
		content = mustDoc(data, code).Markdown
	case "txt", "text":
		data, code, err := call("GET", "/api/v1/docs/"+url.PathEscape(id)+"/text", nil)
		if err != nil {
			fail(err)
		}
		requireStatus(code, 200, data)
		content = string(data)
	case "pdf":
		fail("PDF export is available from the document page's Export menu (PDF / print)")
	default:
		fail(fmt.Sprintf("unsupported export format %q (use md or txt)", *format))
	}
	if *out != "" {
		if err := os.WriteFile(*out, []byte(content), 0o600); err != nil {
			fail(err)
		}
		fmt.Printf("wrote %s\n", *out)
		return
	}
	fmt.Print(content)
}

func update(args []string) {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	title := fs.String("title", "", "new title")
	password := fs.String("password", "", "set a new password gate")
	pwStdin := fs.Bool("password-stdin", false, "read new password gate from stdin")
	clearPW := fs.Bool("clear-password", false, "remove the password gate")
	ttl := fs.String("ttl", "", "new expiry: e.g. 30d, 12h, never")
	baseVersion := fs.Int64("base-version", 0, "only update if the document is still at this version")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fail("usage: mdart update [--title T] [--password P | --password-stdin | --clear-password] [--ttl 30d] <id|url> [file.md | -]")
	}
	pwFlags := 0
	if *password != "" {
		pwFlags++
	}
	if *pwStdin {
		pwFlags++
	}
	if *clearPW {
		pwFlags++
	}
	if pwFlags > 1 {
		fail("choose only one of --password, --password-stdin, or --clear-password")
	}
	id := extractID(fs.Arg(0))
	body := map[string]any{}
	if fs.NArg() > 1 {
		path := fs.Arg(1)
		if path == "-" && *pwStdin {
			fail("cannot read both markdown ('-') and --password-stdin from stdin")
		}
		body["markdown"] = readInput(path)
	}
	if *title != "" {
		body["title"] = *title
	}
	if *password != "" {
		body["password"] = *password
	}
	if *pwStdin {
		body["password"] = readPasswordStdin()
	}
	if *clearPW {
		body["password"] = ""
	}
	if *ttl != "" {
		body["ttl"] = *ttl
	}
	if *baseVersion < 0 {
		fail("base-version must be positive")
	}
	if *baseVersion > 0 {
		body["baseVersion"] = *baseVersion
	}
	if len(body) == 0 {
		fail("nothing to update: pass a file or at least one flag (--title, --password, --clear-password, --ttl)")
	}
	data, code, err := call("PUT", "/api/v1/docs/"+url.PathEscape(id), body)
	if err != nil {
		fail(err)
	}
	d := mustDoc(data, code)
	fmt.Printf("updated %s\n", d.URL)
}

func deleteDoc(args []string) {
	fs := flag.NewFlagSet("delete", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fail("usage: mdart delete <id|url>")
	}
	id := extractID(fs.Arg(0))
	data, code, err := call("DELETE", "/api/v1/docs/"+url.PathEscape(id), nil)
	if err != nil {
		fail(err)
	}
	requireStatus(code, 204, data)
	fmt.Println("deleted")
}

func password(args []string) {
	fs := flag.NewFlagSet("password", flag.ExitOnError)
	set := fs.String("set", "", "password to set")
	stdin := fs.Bool("stdin", false, "read password to set from stdin")
	clear := fs.Bool("clear", false, "remove the password gate")
	_ = fs.Parse(args)
	modes := 0
	if *set != "" {
		modes++
	}
	if *stdin {
		modes++
	}
	if *clear {
		modes++
	}
	if fs.NArg() < 1 || modes != 1 {
		fail("usage: mdart password [--set P | --stdin | --clear] <id|url>")
	}
	id := extractID(fs.Arg(0))
	body := map[string]any{}
	switch {
	case *clear:
		body["password"] = ""
	case *stdin:
		body["password"] = readPasswordStdin()
	default:
		body["password"] = *set
	}
	data, code, err := call("PUT", "/api/v1/docs/"+url.PathEscape(id), body)
	if err != nil {
		fail(err)
	}
	d := mustDoc(data, code)
	if d.Protected {
		fmt.Printf("password set on %s\n", d.URL)
	} else {
		fmt.Printf("password cleared on %s\n", d.URL)
	}
}

func rotate(args []string) {
	fs := flag.NewFlagSet("rotate", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		fail("usage: mdart rotate <id|url>")
	}
	id := extractID(fs.Arg(0))
	data, code, err := call("POST", "/api/v1/docs/"+url.PathEscape(id)+"/rotate", nil)
	if err != nil {
		fail(err)
	}
	d := mustDoc(data, code)
	fmt.Printf("%s\n", d.URL)
	fmt.Printf("  rotated; old id no longer resolves\n")
}

func cleanup(args []string) {
	fs := flag.NewFlagSet("cleanup", flag.ExitOnError)
	expired := fs.Bool("expired", false, "delete expired documents")
	older := fs.Int("older-than-days", 0, "delete documents older than N days")
	_ = fs.Parse(args)
	if !*expired && *older <= 0 {
		fail("usage: mdart cleanup --expired   |   mdart cleanup --older-than-days N")
	}
	body := map[string]any{"expired": *expired, "olderThanDays": *older}
	data, code, err := call("POST", "/api/v1/cleanup", body)
	if err != nil {
		fail(err)
	}
	requireStatus(code, 200, data)
	var res struct {
		Deleted int64 `json:"deleted"`
	}
	unmarshal(data, &res)
	fmt.Printf("deleted %d document(s)\n", res.Deleted)
}

// ── plumbing ───────────────────────────────────────────────────────────────

type docResp struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	URL       string `json:"url"`
	Version   int64  `json:"version"`
	Markdown  string `json:"markdown"`
	Protected bool   `json:"protected"`
	ViewCount int    `json:"viewCount"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
	ExpiresAt int64  `json:"expiresAt"`
}

type revisionResp struct {
	Version   int64  `json:"version"`
	Title     string `json:"title"`
	Markdown  string `json:"markdown"`
	CreatedAt int64  `json:"createdAt"`
}

func call(method, path string, body any) ([]byte, int, error) {
	loadConfigEnv()
	base := strings.TrimRight(env("MDART_URL", ""), "/")
	tok := env("MDART_TOKEN", "")
	if base == "" {
		fail("set MDART_URL (and MDART_TOKEN) in the environment or ~/.config/mdart/env")
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+path, rdr)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return data, resp.StatusCode, nil
}

// loadConfigEnv reads KEY=VALUE pairs from ~/.config/mdart/env (or
// $XDG_CONFIG_HOME/mdart/env) into the process environment without overwriting
// variables that are already set.
func loadConfigEnv() {
	path := configEnvPath()
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	parseEnvIntoProcess(f)
}

func configEnvPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "mdart", "env")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "mdart", "env")
}

func parseEnvIntoProcess(r io.Reader) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k == "" {
			continue
		}
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

// extractID accepts either a bare id or a full URL like https://host/p/<id>.
func extractID(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "/p/"); idx >= 0 {
		s = s[idx+3:]
		if cut := strings.IndexAny(s, "/?#"); cut >= 0 {
			s = s[:cut]
		}
	}
	return s
}

func mustDoc(data []byte, code int) docResp {
	if code < 200 || code >= 300 {
		fail(fmt.Sprintf("server returned %d: %s", code, strings.TrimSpace(string(data))))
	}
	var d docResp
	if err := json.Unmarshal(data, &d); err != nil {
		fail(fmt.Sprintf("bad response: %v", err))
	}
	return d
}

func requireStatus(code, want int, data []byte) {
	if code != want {
		msg := strings.TrimSpace(string(data))
		if msg != "" {
			fail(fmt.Sprintf("server returned %d (wanted %d): %s", code, want, msg))
		}
		fail(fmt.Sprintf("unexpected status %d (wanted %d)", code, want))
	}
}

func readInput(path string) string {
	if path == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			fail(err)
		}
		return string(b)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		fail(err)
	}
	return string(b)
}

func readPasswordStdin() string {
	sc := bufio.NewScanner(os.Stdin)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			fail(err)
		}
		fail("password from stdin is empty")
	}
	pw := strings.TrimRight(sc.Text(), "\r\n")
	if pw == "" {
		fail("password from stdin is empty")
	}
	return pw
}

func titleFromPath(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

func ftime(unix int64) string {
	if unix == 0 {
		return "-"
	}
	return time.Unix(unix, 0).UTC().Format("2006-01-02")
}

func unmarshal(data []byte, v any) {
	if err := json.Unmarshal(data, v); err != nil {
		fail(fmt.Sprintf("bad response: %v", err))
	}
}

func validateTokenConfig(apiToken, oidcIssuer string) error {
	hasOIDC := strings.TrimSpace(oidcIssuer) != ""
	if apiToken == "" && !hasOIDC {
		return fmt.Errorf("MDART_API_TOKEN must be at least %d characters (generate with: openssl rand -hex 32)", minSecretLen)
	}
	if apiToken != "" && len(apiToken) < minSecretLen {
		return fmt.Errorf("MDART_API_TOKEN must be at least %d characters (generate with: openssl rand -hex 32)", minSecretLen)
	}
	return nil
}

func oidcAudiences(raw, baseURL string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{strings.TrimRight(baseURL, "/") + "/mcp"}
	}
	var out []string
	for _, a := range strings.Split(raw, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envBool(k string, def bool) bool {
	if v := os.Getenv(k); v != "" {
		return v == "1" || v == "true" || v == "yes"
	}
	return def
}

func envDuration(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if v == "0" {
			return 0
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			fail(fmt.Sprintf("invalid %s=%q: %v", k, v, err))
		}
		return d
	}
	return def
}

func fail(err any) {
	fmt.Fprintln(os.Stderr, "mdart:", err)
	os.Exit(1)
}

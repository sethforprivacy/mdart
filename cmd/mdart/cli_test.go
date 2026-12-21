package main

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sethforprivacy/mdart/internal/httpx"
	"github.com/sethforprivacy/mdart/internal/store"
)

const cliTestToken = "0123456789abcdef0123456789abcdef"

func newCLIServer(t *testing.T) (*httptest.Server, store.Store) {
	t.Helper()
	st, err := store.Open(store.Config{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv := httpx.New(st, httpx.Config{
		APIToken:     cliTestToken,
		BaseURL:      "https://md.example.com",
		CookieSecret: []byte("fedcba9876543210fedcba9876543210"),
		CookieSecure: true,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = st.Close()
	})
	t.Setenv("MDART_URL", ts.URL)
	t.Setenv("MDART_TOKEN", cliTestToken)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	return ts, st
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatalf("create stdout temp: %v", err)
	}
	os.Stdout = f
	defer func() { os.Stdout = old }()
	fn()
	if err := f.Close(); err != nil {
		t.Fatalf("close stdout temp: %v", err)
	}
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatalf("read stdout temp: %v", err)
	}
	return string(b)
}

func withStdin(t *testing.T, input string, fn func()) {
	t.Helper()
	old := os.Stdin
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatalf("create stdin temp: %v", err)
	}
	if _, err := f.WriteString(input); err != nil {
		t.Fatalf("write stdin temp: %v", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatalf("seek stdin temp: %v", err)
	}
	os.Stdin = f
	defer func() {
		os.Stdin = old
		_ = f.Close()
	}()
	fn()
}

func entityID(t *testing.T, out string) string {
	t.Helper()
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	url := strings.Fields(line)[0]
	id := extractID(url)
	if id == "" {
		t.Fatalf("could not extract id from output %q", out)
	}
	return id
}

func TestCLICommandsEndToEnd(t *testing.T) {
	ts, st := newCLIServer(t)
	dir := t.TempDir()
	doc1 := filepath.Join(dir, "lesson.md")
	if err := os.WriteFile(doc1, []byte("# Lesson\n\nBody text"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc2 := filepath.Join(dir, "new.md")
	if err := os.WriteFile(doc2, []byte("# New Title\n\nNew body"), 0o600); err != nil {
		t.Fatal(err)
	}

	// health
	health([]string{"-url", ts.URL + "/healthz"})

	// publish with explicit title, TTL, and inferred title from stdin.
	out := captureStdout(t, func() {
		publish([]string{"--title", "Lesson Plan", "--ttl", "2d", doc1})
	})
	if !strings.Contains(out, "https://md.example.com/p/") || !strings.Contains(out, "protected=false") {
		t.Fatalf("publish output = %q", out)
	}
	id := entityID(t, out)

	out = captureStdout(t, func() {
		withStdin(t, "# Stdin Doc\n\nStdin body", func() {
			publish([]string{"-"})
		})
	})
	stdinID := entityID(t, out)
	if stdinID == id {
		t.Fatalf("stdin publish reused id %s", id)
	}

	// publish with --password-stdin and MDART_DOC_PASSWORD.
	out = captureStdout(t, func() {
		withStdin(t, "sekret\n", func() {
			publish([]string{"--password-stdin", doc1})
		})
	})
	if !strings.Contains(out, "protected=true") {
		t.Errorf("password publish output = %q", out)
	}
	protectedID := entityID(t, out)
	t.Setenv("MDART_DOC_PASSWORD", "envpw")
	out = captureStdout(t, func() {
		publish([]string{"--title", "Env Password", doc1})
	})
	if !strings.Contains(out, "protected=true") {
		t.Errorf("MDART_DOC_PASSWORD publish output = %q", out)
	}

	// list
	out = captureStdout(t, func() { list(nil) })
	for _, want := range []string{"ID", "TITLE", "PROTECTED", "Lesson Plan", protectedID, "true"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}

	// get with and without content
	out = captureStdout(t, func() { get([]string{id}) })
	if !strings.Contains(out, "title:     Lesson Plan") || strings.Contains(out, "# Lesson") {
		t.Errorf("get output = %q", out)
	}
	out = captureStdout(t, func() { get([]string{"--content", id}) })
	if !strings.Contains(out, "# Lesson") || !strings.Contains(out, "Body text") {
		t.Errorf("get --content output = %q", out)
	}

	// update title/file/password/TTL/stdin.
	out = captureStdout(t, func() {
		update([]string{"--title", "Renamed", "--clear-password", id, doc2})
	})
	if !strings.Contains(out, "updated https://md.example.com/p/"+id) {
		t.Errorf("update output = %q", out)
	}
	out = captureStdout(t, func() {
		withStdin(t, "pw2\n", func() {
			update([]string{"--password-stdin", id})
		})
	})
	if !strings.Contains(out, "updated https://md.example.com/p/"+id) {
		t.Errorf("update password output = %q", out)
	}
	out = captureStdout(t, func() {
		update([]string{"--password", "pw3", "--ttl", "never", id})
	})
	if !strings.Contains(out, "updated ") {
		t.Errorf("update flags output = %q", out)
	}
	out = captureStdout(t, func() {
		withStdin(t, "# From stdin update", func() {
			update([]string{"--ttl", "12h", id, "-"})
		})
	})
	if !strings.Contains(out, "updated ") {
		t.Errorf("update stdin output = %q", out)
	}
	out = captureStdout(t, func() { get([]string{"--content", id}) })
	if !strings.Contains(out, "title:     Renamed") || !strings.Contains(out, "# From stdin update") {
		t.Errorf("updated doc = %q", out)
	}

	// password set/clear/stdin
	out = captureStdout(t, func() { password([]string{"--set", "pw4", id}) })
	if !strings.Contains(out, "password set on ") {
		t.Errorf("password set output = %q", out)
	}
	out = captureStdout(t, func() { password([]string{"--clear", id}) })
	if !strings.Contains(out, "password cleared on ") {
		t.Errorf("password clear output = %q", out)
	}
	out = captureStdout(t, func() {
		withStdin(t, "pw5\r\n", func() {
			password([]string{"--stdin", id})
		})
	})
	if !strings.Contains(out, "password set on ") {
		t.Errorf("password stdin output = %q", out)
	}

	// rotate then delete
	out = captureStdout(t, func() { rotate([]string{id}) })
	newID := entityID(t, out)
	if newID == id || !strings.Contains(out, "rotated; old id no longer resolves") {
		t.Errorf("rotate output = %q", out)
	}
	out = captureStdout(t, func() { deleteDoc([]string{newID}) })
	if strings.TrimSpace(out) != "deleted" {
		t.Errorf("delete output = %q", out)
	}

	// cleanup expired and older-than-days using pre-seeded store docs.
	now := time.Now()
	if err := st.Create(store.Doc{ID: "expireddoc", Title: "Expired", Markdown: "x", CreatedAt: now.Add(-2 * time.Hour).Unix(), UpdatedAt: now.Add(-2 * time.Hour).Unix(), ExpiresAt: now.Add(-time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() { cleanup([]string{"--expired"}) })
	if !strings.Contains(out, "deleted 1 document(s)") {
		t.Errorf("cleanup expired output = %q", out)
	}
	if err := st.Create(store.Doc{ID: "olddoc", Title: "Old", Markdown: "x", CreatedAt: now.AddDate(0, 0, -10).Unix(), UpdatedAt: now.AddDate(0, 0, -10).Unix()}); err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() { cleanup([]string{"--older-than-days", "5"}) })
	if !strings.Contains(out, "deleted 1 document(s)") {
		t.Errorf("cleanup older output = %q", out)
	}

	// Direct plumbing success paths.
	data, code, err := call("GET", "/healthz", nil)
	if err != nil || code != 200 || !strings.Contains(string(data), `"ok":true`) {
		t.Errorf("call healthz = %q %d %v", data, code, err)
	}
	data, code, err = call("POST", "/api/v1/docs", map[string]any{"markdown": "via call"})
	if err != nil || code != 201 {
		t.Errorf("call create = %q %d %v", data, code, err)
	}
	if d := mustDoc(data, code); d.ID == "" || d.Markdown != "via call" {
		t.Errorf("mustDoc = %+v", d)
	}
	requireStatus(204, 204, nil)
	requireStatus(200, 200, []byte("ok"))
	var parsed docResp
	unmarshal(data, &parsed)
	if parsed.ID == "" {
		t.Errorf("unmarshal failed: %+v", parsed)
	}
}

func TestCLIHelpers(t *testing.T) {
	// readInput file and stdin.
	dir := t.TempDir()
	path := filepath.Join(dir, "input.md")
	if err := os.WriteFile(path, []byte("file contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readInput(path); got != "file contents" {
		t.Errorf("readInput file = %q", got)
	}
	got := ""
	withStdin(t, "stdin contents", func() { got = readInput("-") })
	if got != "stdin contents" {
		t.Errorf("readInput stdin = %q", got)
	}
	pw := ""
	withStdin(t, "secret\r\n", func() { pw = readPasswordStdin() })
	if pw != "secret" {
		t.Errorf("readPasswordStdin = %q", pw)
	}
	if got := titleFromPath("/a/b/lesson.plan.md"); got != "lesson.plan" {
		t.Errorf("titleFromPath = %q", got)
	}
	if ftime(0) != "-" || ftime(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).Unix()) != "2026-06-01" {
		t.Errorf("ftime = %q / %q", ftime(0), ftime(1))
	}

	t.Setenv("MDART_TEST_BOOL", "yes")
	if !envBool("MDART_TEST_BOOL", false) || !envBool("MDART_TEST_MISSING", true) {
		t.Error("envBool mismatch")
	}
	t.Setenv("MDART_TEST_DUR", "15m")
	if d := envDuration("MDART_TEST_DUR", time.Second); d != 15*time.Minute {
		t.Errorf("envDuration = %v", d)
	}
	t.Setenv("MDART_TEST_DUR", "0")
	if d := envDuration("MDART_TEST_DUR", time.Second); d != 0 {
		t.Errorf("envDuration 0 = %v", d)
	}
	if d := envDuration("MDART_TEST_MISSING", time.Second); d != time.Second {
		t.Errorf("envDuration default = %v", d)
	}
	if got := env("MDART_TEST_MISSING", "fallback"); got != "fallback" {
		t.Errorf("env default = %q", got)
	}

	// loadConfigEnv reads XDG config without overwriting existing variables.
	xdg := t.TempDir()
	cfgDir := filepath.Join(xdg, "mdart")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "env"), []byte("MDART_TEST_CLI_FILE='loaded'\nMDART_TEST_CLI_EXISTING=from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const fileKey = "MDART_TEST_CLI_FILE"
	const existingKey = "MDART_TEST_CLI_EXISTING"
	oldFile, hadFile := os.LookupEnv(fileKey)
	oldExisting, hadExisting := os.LookupEnv(existingKey)
	_ = os.Unsetenv(fileKey)
	_ = os.Unsetenv(existingKey)
	t.Cleanup(func() {
		restoreEnv(fileKey, oldFile, hadFile)
		restoreEnv(existingKey, oldExisting, hadExisting)
	})
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv(existingKey, "from-env")
	if got := configEnvPath(); got != filepath.Join(cfgDir, "env") {
		t.Errorf("configEnvPath = %q", got)
	}
	loadConfigEnv()
	if got := os.Getenv(fileKey); got != "loaded" {
		t.Errorf("loadConfigEnv loaded %q, want loaded", got)
	}
	if got := os.Getenv(existingKey); got != "from-env" {
		t.Errorf("loadConfigEnv overwrote existing value: %q", got)
	}

	// parseEnvIntoProcess handles comments, export, quotes and invalid lines.
	input := "# comment\n\nexport MDART_TEST_PARSE_A=plain\nMDART_TEST_PARSE_B='quoted'\nnoequals\n=novalue\nMDART_TEST_PARSE_EXISTING=from-file\n"
	t.Setenv("MDART_TEST_PARSE_EXISTING", "from-env")
	for _, k := range []string{"MDART_TEST_PARSE_A", "MDART_TEST_PARSE_B"} {
		if old, had := os.LookupEnv(k); had {
			t.Cleanup(func() { restoreEnv(k, old, had) })
		} else {
			t.Cleanup(func() { _ = os.Unsetenv(k) })
		}
		_ = os.Unsetenv(k)
	}
	parseEnvIntoProcess(strings.NewReader(input))
	if os.Getenv("MDART_TEST_PARSE_A") != "plain" || os.Getenv("MDART_TEST_PARSE_B") != "quoted" || os.Getenv("MDART_TEST_PARSE_EXISTING") != "from-env" {
		t.Errorf("parseEnvIntoProcess values A=%q B=%q existing=%q", os.Getenv("MDART_TEST_PARSE_A"), os.Getenv("MDART_TEST_PARSE_B"), os.Getenv("MDART_TEST_PARSE_EXISTING"))
	}

	// runSweeper deletes expired docs and exits on context cancellation.
	st, err := store.Open(store.Config{DBPath: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	if err := st.Create(store.Doc{ID: "sweepme", Title: "Expired", Markdown: "x", CreatedAt: now.Unix(), UpdatedAt: now.Unix(), ExpiresAt: now.Add(-time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runSweeper(ctx, st, 5*time.Millisecond)
	if _, err := st.Get("sweepme"); err != store.ErrNotFound {
		t.Errorf("sweeper did not delete expired doc: %v", err)
	}
}

func restoreEnv(key, value string, existed bool) {
	if existed {
		_ = os.Setenv(key, value)
	} else {
		_ = os.Unsetenv(key)
	}
}

func TestCLIVersionsRestoreAndExport(t *testing.T) {
	_, _ = newCLIServer(t)
	dir := t.TempDir()
	v1 := filepath.Join(dir, "v1.md")
	v2 := filepath.Join(dir, "v2.md")
	if err := os.WriteFile(v1, []byte("# Version One\n\nFirst body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte("# Version Two\n\nSecond body\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() { publish([]string{v1}) })
	id := entityID(t, out)

	out = captureStdout(t, func() {
		update([]string{"--title", "Version Two", "--base-version", "1", id, v2})
	})
	if !strings.Contains(out, "updated https://md.example.com/p/"+id) {
		t.Fatalf("update output = %q", out)
	}

	// get reports the current version; --version reads the historical snapshot.
	out = captureStdout(t, func() { get([]string{id}) })
	if !strings.Contains(out, "version:   2") {
		t.Errorf("get current version output = %q", out)
	}
	out = captureStdout(t, func() { get([]string{"--version", "1", "--content", id}) })
	if !strings.Contains(out, "version:   1") || !strings.Contains(out, "First body") || strings.Contains(out, "Second body") {
		t.Errorf("get historical output = %q", out)
	}

	out = captureStdout(t, func() { versions([]string{id}) })
	if !strings.Contains(out, "VERSION") || !strings.Contains(out, "Version Two") || !strings.Contains(out, "Version One") {
		t.Errorf("versions output = %q", out)
	}

	// Markdown and plain-text export to stdout and files.
	out = captureStdout(t, func() { exportDoc([]string{"--format", "md", id}) })
	if out != "# Version Two\n\nSecond body\n" {
		t.Errorf("export md stdout = %q", out)
	}
	out = captureStdout(t, func() { exportDoc([]string{"--format", "txt", id}) })
	if !strings.Contains(out, "Version Two") || !strings.Contains(out, "Second body") || strings.Contains(out, "# Version") {
		t.Errorf("export txt stdout = %q", out)
	}
	mdOut := filepath.Join(dir, "out.md")
	out = captureStdout(t, func() { exportDoc([]string{"--format", "md", "-o", mdOut, id}) })
	if !strings.Contains(out, "wrote "+mdOut) {
		t.Errorf("export -o output = %q", out)
	}
	if got, _ := os.ReadFile(mdOut); string(got) != "# Version Two\n\nSecond body\n" {
		t.Errorf("exported md file = %q", got)
	}
	txtOut := filepath.Join(dir, "out.txt")
	out = captureStdout(t, func() { exportDoc([]string{"--format", "text", "-o", txtOut, id}) })
	if !strings.Contains(out, "wrote "+txtOut) {
		t.Errorf("export txt -o output = %q", out)
	}
	if got, _ := os.ReadFile(txtOut); !strings.Contains(string(got), "Second body") {
		t.Errorf("exported txt file = %q", got)
	}

	// Restore version 1 as a new head revision (version 3).
	out = captureStdout(t, func() { restore([]string{id, "1"}) })
	if !strings.Contains(out, "restored https://md.example.com/p/"+id+" to version 1 (now version 3)") {
		t.Errorf("restore output = %q", out)
	}
	out = captureStdout(t, func() { get([]string{"--content", id}) })
	if !strings.Contains(out, "version:   3") || !strings.Contains(out, "First body") {
		t.Errorf("get after restore = %q", out)
	}
}

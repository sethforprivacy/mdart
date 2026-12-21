package httpx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearerTransport struct{ token string }

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return http.DefaultTransport.RoundTrip(clone)
}

func newMCPTestSession(t *testing.T, nowFn func() time.Time) (*Server, *httptest.Server, *mcp.ClientSession) {
	t.Helper()
	srv, h := newTestServer(t, nowFn)
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "mdart-test", Version: "1.0.0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             ts.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: bearerTransport{token: testToken}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return srv, ts, cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	return res
}

func toolText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("tool result has no content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("tool content type = %T, want *mcp.TextContent", res.Content[0])
	}
	return tc.Text
}

func decodeTool[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool returned error: %s", toolText(t, res))
	}
	var out T
	if err := json.Unmarshal([]byte(toolText(t, res)), &out); err != nil {
		t.Fatalf("decode tool result %q: %v", toolText(t, res), err)
	}
	return out
}

func TestMCPAuthAndTools(t *testing.T) {
	_, h := newTestServer(t, time.Now)

	for _, tc := range []struct {
		name   string
		method string
		auth   string
		status int
	}{
		{"missing token", "POST", "", http.StatusUnauthorized},
		{"wrong token", "POST", "Bearer wrong", http.StatusUnauthorized},
		{"bare token", "POST", testToken, http.StatusUnauthorized},
		{"GET without token", "GET", "", http.StatusUnauthorized},
		{"GET with token is not allowed statelessly", "GET", "Bearer " + testToken, http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
			req.Header.Set("Content-Type", "application/json")
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Errorf("status = %d, want %d (body: %s)", w.Code, tc.status, w.Body.String())
			}
			if tc.status == http.StatusUnauthorized && !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("WWW-Authenticate = %q, want Bearer challenge", w.Header().Get("WWW-Authenticate"))
			}
		})
	}

	_, _, cs := newMCPTestSession(t, time.Now)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	want := map[string]bool{
		"publish_document":         false,
		"list_documents":           true,
		"get_document":             true,
		"list_document_versions":   true,
		"update_document":          false,
		"restore_document_version": false,
		"set_document_password":    false,
		"rotate_document":          false,
		"delete_document":          false,
		"cleanup_documents":        false,
	}
	if len(res.Tools) != len(want) {
		t.Errorf("got %d tools, want %d", len(res.Tools), len(want))
	}
	for _, tool := range res.Tools {
		readOnly, ok := want[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		if tool.Annotations == nil {
			t.Errorf("%s: missing annotations", tool.Name)
			continue
		}
		if tool.Annotations.ReadOnlyHint != readOnly {
			t.Errorf("%s: readOnlyHint = %v, want %v", tool.Name, tool.Annotations.ReadOnlyHint, readOnly)
		}
		if tool.Name == "publish_document" && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint {
			t.Errorf("publish_document marked destructive")
		}
		if tool.Name == "delete_document" && (tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint) {
			t.Errorf("delete_document not marked destructive")
		}
	}

	// Unknown arguments are rejected as a tool error, not silently dropped.
	bad := callTool(t, cs, "publish_document", map[string]any{"markdown": "hi", "bogus": true})
	if !bad.IsError || !strings.Contains(toolText(t, bad), "bogus") {
		t.Errorf("unknown argument result = isError:%v text:%q", bad.IsError, toolText(t, bad))
	}
}

func TestMCPDocumentLifecycle(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	_, ts, cs := newMCPTestSession(t, func() time.Time { return now })

	// Publish infers the title from the first H1.
	res := callTool(t, cs, "publish_document", map[string]any{
		"markdown": "# My Doc\n\nHello world",
		"ttl":      "2h",
	})
	doc := decodeTool[mcpDoc](t, res)
	if doc.Title != "My Doc" || doc.Protected || !strings.HasSuffix(doc.URL, "/p/"+doc.ID) || doc.RawURL != doc.URL+"/raw" {
		t.Fatalf("unexpected publish result: %+v", doc)
	}
	resp, err := http.Get(ts.URL + "/p/" + doc.ID)
	if err != nil {
		t.Fatalf("GET public page: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("public page status = %d, want 200", resp.StatusCode)
	}
	resp, err = http.Get(ts.URL + "/p/" + doc.ID + "/raw")
	if err != nil {
		t.Fatalf("GET raw: %v", err)
	}
	raw := make([]byte, 1024)
	n, _ := resp.Body.Read(raw)
	resp.Body.Close()
	if !strings.HasPrefix(string(raw[:n]), "# My Doc") {
		t.Errorf("raw markdown = %q", string(raw[:n]))
	}

	// List returns metadata only.
	listed := decodeTool[listOutput](t, callTool(t, cs, "list_documents", nil)).Documents
	if len(listed) != 1 || listed[0].ID != doc.ID || listed[0].Markdown != "" {
		t.Errorf("unexpected list: %+v", listed)
	}

	// Get accepts the full URL and only includes content on request.
	got := decodeTool[mcpDoc](t, callTool(t, cs, "get_document", map[string]any{"id": doc.URL}))
	if got.ID != doc.ID || got.Markdown != "" {
		t.Errorf("get without content: %+v", got)
	}
	got = decodeTool[mcpDoc](t, callTool(t, cs, "get_document", map[string]any{"id": doc.ID, "include_content": true}))
	if got.Markdown != "# My Doc\n\nHello world" {
		t.Errorf("get with content markdown = %q", got.Markdown)
	}

	// Update title and content in place.
	updated := decodeTool[mcpDoc](t, callTool(t, cs, "update_document", map[string]any{
		"id":       doc.ID,
		"title":    "Renamed",
		"markdown": "# Renamed\n\nUpdated body",
	}))
	if updated.ID != doc.ID || updated.Title != "Renamed" {
		t.Errorf("unexpected update: %+v", updated)
	}
	none := callTool(t, cs, "update_document", map[string]any{"id": doc.ID})
	if !none.IsError || !strings.Contains(toolText(t, none), "nothing to update") {
		t.Errorf("empty update = isError:%v text:%q", none.IsError, toolText(t, none))
	}

	// Password set gates the public page; clear removes the gate.
	set := decodeTool[mcpDoc](t, callTool(t, cs, "set_document_password", map[string]any{
		"id": doc.ID, "password": "pw1",
	}))
	if !set.Protected {
		t.Errorf("document not protected after set: %+v", set)
	}
	resp, err = http.Get(ts.URL + "/p/" + doc.ID)
	if err != nil {
		t.Fatalf("GET protected page: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("protected page status = %d, want 401", resp.StatusCode)
	}
	badPW := callTool(t, cs, "set_document_password", map[string]any{
		"id": doc.ID, "password": "pw2", "clear": true,
	})
	if !badPW.IsError {
		t.Errorf("setting password and clear together should fail")
	}
	cleared := decodeTool[mcpDoc](t, callTool(t, cs, "set_document_password", map[string]any{
		"id": doc.ID, "clear": true,
	}))
	if cleared.Protected {
		t.Errorf("document still protected after clear")
	}
	resp, err = http.Get(ts.URL + "/p/" + doc.ID)
	if err != nil {
		t.Fatalf("GET unprotected page: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("unprotected page status = %d, want 200", resp.StatusCode)
	}

	// Rotate gives a new id and the old link stops resolving.
	rotated := decodeTool[mcpDoc](t, callTool(t, cs, "rotate_document", map[string]any{"id": doc.ID}))
	if rotated.ID == doc.ID || rotated.URL == doc.URL {
		t.Errorf("rotate did not change id: old=%+v new=%+v", doc, rotated)
	}
	resp, _ = http.Get(ts.URL + "/p/" + doc.ID)
	if resp != nil {
		resp.Body.Close()
	}
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Errorf("old link status = %v, want 404", resp)
	}
	resp, _ = http.Get(ts.URL + "/p/" + rotated.ID)
	if resp != nil {
		resp.Body.Close()
	}
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Errorf("rotated link status = %v, want 200", resp)
	}

	// Expiry and cleanup.
	expired := decodeTool[mcpDoc](t, callTool(t, cs, "publish_document", map[string]any{
		"title": "Short", "markdown": "short-lived", "ttl": "1h",
	}))
	if expired.Title != "Short" {
		t.Errorf("explicit title not used: %+v", expired)
	}
	now = now.Add(3 * time.Hour)
	cleanup := decodeTool[cleanupOutput](t, callTool(t, cs, "cleanup_documents", map[string]any{"expired": true}))
	if cleanup.Deleted != 2 {
		t.Errorf("cleanup deleted = %d, want 2", cleanup.Deleted)
	}
	listed = decodeTool[listOutput](t, callTool(t, cs, "list_documents", nil)).Documents
	if len(listed) != 0 {
		t.Errorf("list after cleanup = %+v, want empty", listed)
	}
	if res := callTool(t, cs, "cleanup_documents", map[string]any{}); !res.IsError {
		t.Errorf("cleanup without criteria should be a tool error")
	}

	// Delete and missing-document errors.
	doomed := decodeTool[mcpDoc](t, callTool(t, cs, "publish_document", map[string]any{"markdown": "bye"}))
	if doomed.Title != "Untitled" {
		t.Errorf("no-H1 title = %q, want Untitled", doomed.Title)
	}
	del := decodeTool[deleteOutput](t, callTool(t, cs, "delete_document", map[string]any{"id": doomed.ID}))
	if !del.Deleted {
		t.Errorf("delete output = %+v, want deleted=true", del)
	}
	missing := callTool(t, cs, "get_document", map[string]any{"id": doomed.ID})
	if !missing.IsError || !strings.Contains(toolText(t, missing), "document not found") {
		t.Errorf("missing get = isError:%v text:%q", missing.IsError, toolText(t, missing))
	}

	// Empty markdown and invalid TTL come back as tool errors with the REST messages.
	empty := callTool(t, cs, "publish_document", map[string]any{"markdown": "   "})
	if !empty.IsError || !strings.Contains(toolText(t, empty), "markdown is required") {
		t.Errorf("empty publish = isError:%v text:%q", empty.IsError, toolText(t, empty))
	}
	badTTL := callTool(t, cs, "publish_document", map[string]any{"markdown": "x", "ttl": "+30d"})
	if !badTTL.IsError || !strings.Contains(toolText(t, badTTL), "invalid ttl") {
		t.Errorf("bad ttl = isError:%v text:%q", badTTL.IsError, toolText(t, badTTL))
	}
}

func TestMCPInitializeAnnotationsAndSchemas(t *testing.T) {
	_, _, cs := newMCPTestSession(t, time.Now)
	ir := cs.InitializeResult()
	if ir == nil {
		t.Fatal("InitializeResult is nil")
	}
	if ir.ServerInfo == nil || ir.ServerInfo.Name != "mdart" || ir.ServerInfo.Version != "1.0.0-test" {
		t.Errorf("server info = %+v", ir.ServerInfo)
	}
	if !strings.Contains(ir.Instructions, "unguessable") || !strings.Contains(ir.Instructions, "Never publish credentials") {
		t.Errorf("unexpected instructions: %q", ir.Instructions)
	}

	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	type wantMeta struct {
		readOnly bool
		destruct bool
		idemp    bool
	}
	want := map[string]wantMeta{
		"publish_document":         {false, false, false},
		"list_documents":           {true, false, true},
		"get_document":             {true, false, true},
		"list_document_versions":   {true, false, true},
		"update_document":          {false, false, true},
		"restore_document_version": {false, false, false},
		"set_document_password":    {false, false, true},
		"rotate_document":          {false, true, false},
		"delete_document":          {false, true, true},
		"cleanup_documents":        {false, true, true},
	}
	for _, tool := range res.Tools {
		wm, ok := want[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %q", tool.Name)
			continue
		}
		if tool.Description == "" || tool.Title == "" {
			t.Errorf("%s: missing description/title", tool.Name)
		}
		if tool.Annotations == nil {
			t.Errorf("%s: missing annotations", tool.Name)
			continue
		}
		if tool.Annotations.ReadOnlyHint != wm.readOnly || tool.Annotations.IdempotentHint != wm.idemp ||
			tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint != wm.destruct ||
			tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
			t.Errorf("%s: annotations = %+v, want %+v", tool.Name, tool.Annotations, wm)
		}
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Errorf("%s: marshal schema: %v", tool.Name, err)
			continue
		}
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Errorf("%s: unmarshal schema: %v", tool.Name, err)
			continue
		}
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Errorf("%s: unexpected schema: %s", tool.Name, raw)
		}
		outRaw, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Errorf("%s: marshal output schema: %v", tool.Name, err)
			continue
		}
		var outSchema map[string]any
		if err := json.Unmarshal(outRaw, &outSchema); err != nil {
			t.Errorf("%s: unmarshal output schema: %v", tool.Name, err)
			continue
		}
		if outSchema["type"] != "object" {
			t.Errorf("%s: output schema type = %v, want object (%s)", tool.Name, outSchema["type"], outRaw)
		}
		required, _ := schema["required"].([]any)
		switch tool.Name {
		case "publish_document":
			if len(required) != 1 || required[0] != "markdown" {
				t.Errorf("publish required = %v", required)
			}
		case "list_documents", "cleanup_documents":
			if len(required) != 0 {
				t.Errorf("%s required = %v, want none", tool.Name, required)
			}
		case "restore_document_version":
			if len(required) != 2 || required[0] != "id" || required[1] != "version" {
				t.Errorf("%s required = %v, want [id version]", tool.Name, required)
			}
		default:
			if len(required) != 1 || required[0] != "id" {
				t.Errorf("%s required = %v", tool.Name, required)
			}
		}
	}
}

func TestMCPNoTokenAndTransportErrors(t *testing.T) {
	_, h := newTestServerWithConfig(t, time.Now, func(c *Config) { c.APIToken = "" })
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer anything")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "no API token configured") {
		t.Errorf("MCP with no configured token = %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("MCP Cache-Control = %q, want no-store", w.Header().Get("Cache-Control"))
	}

	_, h = newTestServer(t, time.Now)
	// Invalid JSON with valid auth is rejected by the SDK transport.
	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(`{not json`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+testToken)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("malformed MCP JSON = %d %q, want 400", w.Code, w.Body.String())
	}

	// Bodies over MaxBody are rejected before reaching the MCP handler.
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"publish_document","arguments":{"markdown":"` + strings.Repeat("a", 2048) + `"}}}`
	req = httptest.NewRequest("POST", "/mcp", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+testToken)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized MCP request = %d, want 413", w.Code)
	}

	// The challenge response writer preserves existing challenges and unwraps.
	rr := httptest.NewRecorder()
	bw := &bearerChallengeWriter{ResponseWriter: rr}
	if bw.Unwrap() != rr {
		t.Error("bearerChallengeWriter.Unwrap did not return the underlying writer")
	}
	bw.WriteHeader(http.StatusUnauthorized)
	if rr.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("bearerChallengeWriter missing challenge: %q", rr.Header().Get("WWW-Authenticate"))
	}
	rr = httptest.NewRecorder()
	rr.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	bw = &bearerChallengeWriter{ResponseWriter: rr}
	bw.WriteHeader(http.StatusUnauthorized)
	if rr.Header().Get("WWW-Authenticate") != `Bearer error="invalid_token"` {
		t.Errorf("bearerChallengeWriter overwrote challenge: %q", rr.Header().Get("WWW-Authenticate"))
	}
}

func TestMCPAllToolEdgeCases(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	_, ts, cs := newMCPTestSession(t, func() time.Time { return now })

	// Missing required arguments fail input validation as a tool error.
	for _, name := range []string{"publish_document", "get_document", "list_document_versions", "update_document", "restore_document_version", "set_document_password", "rotate_document", "delete_document"} {
		res := callTool(t, cs, name, map[string]any{})
		if !res.IsError {
			t.Errorf("%s with no args: expected tool error", name)
		}
	}

	// Publish variants: explicit title, password, invalid inputs.
	pub := decodeTool[mcpDoc](t, callTool(t, cs, "publish_document", map[string]any{
		"title": "Explicit", "markdown": "no heading", "password": "pw1", "ttl": "1h",
	}))
	if pub.Title != "Explicit" || !pub.Protected || pub.ExpiresAt != now.Add(time.Hour).Unix() {
		t.Errorf("unexpected publish result: %+v", pub)
	}
	resp, err := http.Get(ts.URL + "/p/" + pub.ID)
	if err != nil {
		t.Fatalf("GET protected page: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("published protected page = %d, want 401", resp.StatusCode)
	}
	for _, args := range []map[string]any{
		{"markdown": "   "},
		{"markdown": "x", "title": strings.Repeat("t", maxTitleLen+1)},
		{"markdown": "x", "ttl": "+30d"},
	} {
		res := callTool(t, cs, "publish_document", args)
		if !res.IsError {
			t.Errorf("publish args=%v: expected error", args)
		}
	}

	// List is newest-first.
	now = now.Add(time.Minute)
	second := decodeTool[mcpDoc](t, callTool(t, cs, "publish_document", map[string]any{"markdown": "# Second"}))
	listed := decodeTool[listOutput](t, callTool(t, cs, "list_documents", nil)).Documents
	if len(listed) != 2 || listed[0].ID != second.ID || listed[1].ID != pub.ID {
		t.Errorf("list ordering = %+v", listed)
	}

	// Get accepts URL, not-found and invalid-id errors.
	got := decodeTool[mcpDoc](t, callTool(t, cs, "get_document", map[string]any{"id": pub.URL, "include_content": true}))
	if got.ID != pub.ID || got.Markdown != "no heading" {
		t.Errorf("get by URL/content: %+v", got)
	}
	for _, id := range []string{"missing", "bad id"} {
		res := callTool(t, cs, "get_document", map[string]any{"id": id})
		if !res.IsError || !strings.Contains(toolText(t, res), "document not found") {
			t.Errorf("get %q = isError:%v text=%q", id, res.IsError, toolText(t, res))
		}
	}

	// Update variants and validation failures.
	upd := decodeTool[mcpDoc](t, callTool(t, cs, "update_document", map[string]any{
		"id": second.URL, "ttl": "never",
	}))
	if upd.ExpiresAt != 0 {
		t.Errorf("update ttl never: %+v", upd)
	}
	upd = decodeTool[mcpDoc](t, callTool(t, cs, "update_document", map[string]any{
		"id": second.ID, "ttl": "12h",
	}))
	if upd.ExpiresAt != now.Add(12*time.Hour).Unix() {
		t.Errorf("update ttl 12h: %+v", upd)
	}
	upd = decodeTool[mcpDoc](t, callTool(t, cs, "update_document", map[string]any{
		"id": second.ID, "ttl": "never",
	}))
	if upd.ExpiresAt != 0 {
		t.Errorf("update ttl never again: %+v", upd)
	}
	upd = decodeTool[mcpDoc](t, callTool(t, cs, "update_document", map[string]any{
		"id": second.ID, "markdown": "# Second Updated",
	}))
	if upd.Markdown != "" {
		t.Errorf("update should not return markdown: %+v", upd)
	}
	got = decodeTool[mcpDoc](t, callTool(t, cs, "get_document", map[string]any{"id": second.ID, "include_content": true}))
	if got.Markdown != "# Second Updated" {
		t.Errorf("updated markdown = %q", got.Markdown)
	}
	for _, args := range []map[string]any{
		{"id": second.ID},
		{"id": second.ID, "markdown": "  "},
		{"id": second.ID, "ttl": "nope"},
		{"id": second.ID, "title": strings.Repeat("t", maxTitleLen+1)},
		{"id": "missing", "title": "x"},
		{"id": second.ID, "extra": true},
	} {
		res := callTool(t, cs, "update_document", args)
		if !res.IsError {
			t.Errorf("update args=%v: expected error", args)
		}
	}

	// Password errors and URL id handling.
	for _, args := range []map[string]any{
		{"id": pub.ID},
		{"id": pub.ID, "password": "pw2", "clear": true},
		{"id": "missing", "password": "pw2"},
		{"id": pub.ID, "password": "pw2", "bogus": 1},
	} {
		if res := callTool(t, cs, "set_document_password", args); !res.IsError {
			t.Errorf("password args=%v: expected error", args)
		}
	}
	cleared := decodeTool[mcpDoc](t, callTool(t, cs, "set_document_password", map[string]any{
		"id": pub.URL, "clear": true,
	}))
	if cleared.Protected {
		t.Errorf("password not cleared via URL: %+v", cleared)
	}

	// Rotate/delete errors and URL handling.
	for _, name := range []string{"rotate_document", "delete_document"} {
		for _, id := range []string{"missing", "bad id"} {
			res := callTool(t, cs, name, map[string]any{"id": id})
			if !res.IsError || !strings.Contains(toolText(t, res), "document not found") {
				t.Errorf("%s %q = isError:%v text=%q", name, id, res.IsError, toolText(t, res))
			}
		}
	}
	rotated := decodeTool[mcpDoc](t, callTool(t, cs, "rotate_document", map[string]any{"id": pub.URL}))
	if rotated.ID == pub.ID || rotated.Title != "Explicit" {
		t.Errorf("rotate by URL: %+v", rotated)
	}
	deleted := decodeTool[deleteOutput](t, callTool(t, cs, "delete_document", map[string]any{"id": rotated.URL}))
	if !deleted.Deleted {
		t.Errorf("delete by URL = %+v", deleted)
	}

	// Cleanup: invalid criteria, unknown argument, older_than_days, and combined criteria.
	if res := callTool(t, cs, "cleanup_documents", map[string]any{"older_than_days": -1}); !res.IsError {
		t.Error("cleanup negative older_than_days should fail")
	}
	if res := callTool(t, cs, "cleanup_documents", map[string]any{"expired": true, "older_than_days": -5}); !res.IsError {
		t.Error("cleanup expired=true with negative older_than_days should fail")
	}
	if res := callTool(t, cs, "cleanup_documents", map[string]any{"bogus": true}); !res.IsError {
		t.Error("cleanup unknown argument should fail")
	}
	if res := callTool(t, cs, "cleanup_documents", map[string]any{"expired": false}); !res.IsError {
		t.Error("cleanup without criteria should fail")
	}
	old := decodeTool[mcpDoc](t, callTool(t, cs, "publish_document", map[string]any{"markdown": "old"}))
	now = now.AddDate(0, 0, 10)
	recent := decodeTool[mcpDoc](t, callTool(t, cs, "publish_document", map[string]any{"markdown": "recent"}))
	cleaned := decodeTool[cleanupOutput](t, callTool(t, cs, "cleanup_documents", map[string]any{"older_than_days": 5}))
	if cleaned.Deleted != 2 {
		t.Errorf("cleanup older deleted = %d, want 2 (old=%s recent=%s)", cleaned.Deleted, old.ID, recent.ID)
	}
	// Combined criteria delete the expired doc as well.
	expired := decodeTool[mcpDoc](t, callTool(t, cs, "publish_document", map[string]any{"markdown": "soon", "ttl": "1h"}))
	now = now.Add(2 * time.Hour)
	cleaned = decodeTool[cleanupOutput](t, callTool(t, cs, "cleanup_documents", map[string]any{
		"expired": true, "older_than_days": 5,
	}))
	if cleaned.Deleted != 1 {
		t.Errorf("cleanup combined deleted = %d, want 1 (expired=%s)", cleaned.Deleted, expired.ID)
	}
	list := decodeTool[listOutput](t, callTool(t, cs, "list_documents", nil)).Documents
	if len(list) != 1 || list[0].ID != recent.ID {
		t.Errorf("final list = %+v, want only %s", list, recent.ID)
	}
}

func TestMCPVersionsConflictAndRestore(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	_, _, cs := newMCPTestSession(t, func() time.Time { return now })

	doc := decodeTool[mcpDoc](t, callTool(t, cs, "publish_document", map[string]any{
		"markdown": "# V1\n\nfirst",
	}))
	if doc.Version != 1 {
		t.Fatalf("publish version = %d, want 1", doc.Version)
	}
	now = now.Add(time.Minute)
	v2 := decodeTool[mcpDoc](t, callTool(t, cs, "update_document", map[string]any{
		"id": doc.ID, "title": "V2", "markdown": "# V2\n\nsecond", "base_version": 1,
	}))
	if v2.Version != 2 {
		t.Fatalf("update version = %d, want 2", v2.Version)
	}
	stale := callTool(t, cs, "update_document", map[string]any{
		"id": doc.ID, "markdown": "stale", "base_version": 1,
	})
	if !stale.IsError || !strings.Contains(toolText(t, stale), "version conflict") {
		t.Fatalf("stale update = isError:%v text:%q", stale.IsError, toolText(t, stale))
	}
	// Metadata-only update (same content) keeps the version.
	same := decodeTool[mcpDoc](t, callTool(t, cs, "update_document", map[string]any{
		"id": doc.ID, "ttl": "12h", "base_version": 2,
	}))
	if same.Version != 2 {
		t.Fatalf("metadata update bumped version: %+v", same)
	}
	versions := decodeTool[listVersionsOutput](t, callTool(t, cs, "list_document_versions", map[string]any{"id": doc.URL}))
	if len(versions.Versions) != 2 || versions.Versions[0].Version != 2 || versions.Versions[1].Version != 1 {
		t.Fatalf("versions = %+v", versions.Versions)
	}
	if versions.Versions[0].Title != "V2" || versions.Versions[1].Title != "V1" {
		t.Fatalf("version titles = %+v", versions.Versions)
	}
	old := decodeTool[mcpDoc](t, callTool(t, cs, "get_document", map[string]any{
		"id": doc.ID, "version": 1,
	}))
	if old.Version != 1 || old.Title != "V1" || old.Markdown != "# V1\n\nfirst" {
		t.Fatalf("historical get = %+v", old)
	}
	for _, args := range []map[string]any{
		{"id": doc.ID, "version": 0},
		{"id": doc.ID, "version": 99},
		{"id": "missing", "version": 1},
	} {
		if res := callTool(t, cs, "get_document", args); !res.IsError {
			t.Errorf("historical get args=%v should fail", args)
		}
	}
	now = now.Add(time.Minute)
	restored := decodeTool[mcpDoc](t, callTool(t, cs, "restore_document_version", map[string]any{
		"id": doc.ID, "version": 1,
	}))
	if restored.Version != 3 || restored.Title != "V1" {
		t.Fatalf("restore result = %+v", restored)
	}
	head := decodeTool[mcpDoc](t, callTool(t, cs, "get_document", map[string]any{
		"id": doc.ID, "include_content": true,
	}))
	if head.Markdown != "# V1\n\nfirst" || head.Version != 3 {
		t.Fatalf("restored head = %+v", head)
	}
	versions = decodeTool[listVersionsOutput](t, callTool(t, cs, "list_document_versions", map[string]any{"id": doc.ID}))
	if len(versions.Versions) != 3 || versions.Versions[0].Version != 3 {
		t.Fatalf("versions after restore = %+v", versions.Versions)
	}
	for _, args := range []map[string]any{
		{"id": doc.ID, "version": 0},
		{"id": doc.ID, "version": 99},
		{"id": "missing", "version": 1},
	} {
		if res := callTool(t, cs, "restore_document_version", args); !res.IsError {
			t.Errorf("restore args=%v should fail", args)
		}
	}
}

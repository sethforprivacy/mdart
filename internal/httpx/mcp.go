package httpx

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sethforprivacy/mdart/internal/crypto"
	"github.com/sethforprivacy/mdart/internal/render"
	"github.com/sethforprivacy/mdart/internal/store"
)

const mcpInstructions = `mdart publishes Markdown files as web pages at unguessable /p/<id> links, with raw Markdown at /p/<id>/raw. Anyone with the link can read a document by default; an optional per-document password gates it.

Workflow:
- The Markdown file on your host is the source of truth. Read it locally and pass its contents to publish_document or update_document; tools do not take file paths.
- Title defaults to the markdown's first H1 heading, falling back to "Untitled". Pass title when there is no H1 or you want a different display title.
- Publish without a password unless the user explicitly asks for one.
- Report the returned url verbatim to the user, and mention whether the document is password-protected.
- Use update_document with the existing id/url to change a document; do not publish a duplicate. Find ids with list_documents.
- Every content change creates an immutable version. Pass base_version from your last get_document to update_document to avoid overwriting concurrent changes; on "version conflict", fetch the current head and merge before retrying.
- list_document_versions shows history; get_document with version reads an old snapshot; restore_document_version copies an old snapshot forward as a new head version.
- Markdown/text exports are available at /p/<id>/raw and /p/<id>/text; PDF is printed from the page in a browser.
- Confirm with the user before delete_document, rotate_document, or cleanup_documents. For cleanup_documents confirm the age window first.
- Changing or clearing a password immediately invalidates existing unlock sessions. rotate_document gives a new unguessable link and breaks the old one.
- Never publish credentials, tokens, .env contents, or other secrets: the server stores Markdown in cleartext, and a password gate hides it only from casual readers.`

const (
	toolTitlePublish  = "Publish document"
	toolTitleList     = "List documents"
	toolTitleGet      = "Get document"
	toolTitleUpdate   = "Update document"
	toolTitlePassword = "Set document password"
	toolTitleRotate   = "Rotate document link"
	toolTitleDelete   = "Delete document"
	toolTitleCleanup  = "Clean up documents"
	toolTitleVersions = "List document versions"
	toolTitleRestore  = "Restore document version"
)

type mcpDoc struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	URL       string `json:"url"`
	RawURL    string `json:"rawUrl"`
	Version   int64  `json:"version"`
	Protected bool   `json:"protected"`
	ViewCount int    `json:"viewCount"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
	ExpiresAt int64  `json:"expiresAt"`
	Markdown  string `json:"markdown,omitempty" jsonschema:"Markdown source; only included when requested"`
}

type mcpRevision struct {
	Version   int64  `json:"version"`
	Title     string `json:"title"`
	CreatedAt int64  `json:"createdAt"`
}

type listVersionsOutput struct {
	Versions []mcpRevision `json:"versions"`
}

func mcpDocFromMeta(m docMeta, markdown string) mcpDoc {
	return mcpDoc{
		ID: m.ID, Title: m.Title, URL: m.URL, RawURL: m.URL + "/raw",
		Version:   m.Version,
		Protected: m.Protected, ViewCount: m.ViewCount,
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt, ExpiresAt: m.ExpiresAt,
		Markdown: markdown,
	}
}

func (s *Server) mcpDocOf(d store.Doc, includeContent bool) mcpDoc {
	markdown := ""
	if includeContent {
		markdown = d.Markdown
	}
	return mcpDocFromMeta(metaOf(d, s.cfg.BaseURL), markdown)
}

type publishInput struct {
	Markdown string `json:"markdown" jsonschema:"Markdown source to publish"`
	Title    string `json:"title,omitempty" jsonschema:"Display title; defaults to the first H1 heading, falling back to Untitled"`
	Password string `json:"password,omitempty" jsonschema:"Optional password gate; omit unless the user asked for one"`
	TTL      string `json:"ttl,omitempty" jsonschema:"Optional expiry such as 30d or 12h; omit for no expiry"`
}

type listInput struct{}

type listOutput struct {
	Documents []mcpDoc `json:"documents"`
}

type getInput struct {
	ID             string `json:"id" jsonschema:"Document id or full /p/<id> URL"`
	IncludeContent bool   `json:"include_content,omitempty" jsonschema:"Include the Markdown source in the result"`
	Version        *int64 `json:"version,omitempty" jsonschema:"Optional historical version number to read instead of the head"`
}

type updateInput struct {
	ID          string  `json:"id" jsonschema:"Document id or full /p/<id> URL"`
	Title       *string `json:"title,omitempty" jsonschema:"New display title"`
	Markdown    *string `json:"markdown,omitempty" jsonschema:"New Markdown source"`
	TTL         *string `json:"ttl,omitempty" jsonschema:"New expiry such as 30d or 12h; use never to remove expiry"`
	BaseVersion *int64  `json:"base_version,omitempty" jsonschema:"Require the document to still be at this version; returns a conflict error otherwise"`
}

type restoreInput struct {
	ID      string `json:"id" jsonschema:"Document id or full /p/<id> URL"`
	Version int64  `json:"version" jsonschema:"Version number to restore (see list_document_versions)"`
}

type passwordInput struct {
	ID       string `json:"id" jsonschema:"Document id or full /p/<id> URL"`
	Password string `json:"password,omitempty" jsonschema:"New password gate; omit when clear is true"`
	Clear    bool   `json:"clear,omitempty" jsonschema:"Set true to remove the password gate"`
}

type idInput struct {
	ID string `json:"id" jsonschema:"Document id or full /p/<id> URL"`
}

type cleanupInput struct {
	Expired       bool `json:"expired,omitempty" jsonschema:"Delete documents whose expiry has passed"`
	OlderThanDays int  `json:"older_than_days,omitempty" jsonschema:"Delete documents created more than this many days ago; must be positive"`
}

type cleanupOutput struct {
	Deleted int64 `json:"deleted"`
}

type deleteOutput struct {
	Deleted bool `json:"deleted"`
}

func (s *Server) newMCPHandler() http.Handler {
	version := s.cfg.Version
	if version == "" {
		version = "dev"
	}
	server := mcp.NewServer(
		&mcp.Implementation{Name: "mdart", Title: "mdart", Version: version},
		&mcp.ServerOptions{Instructions: mcpInstructions},
	)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "publish_document",
		Title:       toolTitlePublish,
		Description: "Publish Markdown as a web page at an unguessable /p/<id> link. Pass the file contents as markdown (this tool does not read host files). Defaults to public link access; set password only when the user asks. Never publish secrets.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitlePublish,
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  false,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpPublish)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_documents",
		Title:       toolTitleList,
		Description: "List published documents (metadata only), newest first.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitleList,
			ReadOnlyHint:    true,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpList)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_document",
		Title:       toolTitleGet,
		Description: "Get a document's metadata by id or /p/<id> URL, optionally with its Markdown source.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitleGet,
			ReadOnlyHint:    true,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpGet)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_document",
		Title:       toolTitleUpdate,
		Description: "Update an existing document's title, Markdown content, or expiry in place; the id and URL stay stable. A content change appends an immutable version. Pass at least one of title, markdown, or ttl, and optionally base_version for conflict detection. Use set_document_password to change the password.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitleUpdate,
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpUpdate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_document_versions",
		Title:       toolTitleVersions,
		Description: "List a document's immutable content versions, newest first (metadata only).",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitleVersions,
			ReadOnlyHint:    true,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpListVersions)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "restore_document_version",
		Title:       toolTitleRestore,
		Description: "Copy an older version's title and Markdown into a new head version. Immutable history is preserved; password and expiry are unchanged.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitleRestore,
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  false,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpRestore)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "set_document_password",
		Title:       toolTitlePassword,
		Description: "Set or clear a document's password gate. Pass password to set it, or clear=true to remove it. Changing the password immediately invalidates existing unlock sessions.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitlePassword,
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpSetPassword)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "rotate_document",
		Title:       toolTitleRotate,
		Description: "Give a document a new unguessable /p/<id> link; the old id stops resolving immediately. Confirm with the user before rotating.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitleRotate,
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(true),
			IdempotentHint:  false,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpRotate)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "delete_document",
		Title:       toolTitleDelete,
		Description: "Permanently delete a document. Confirm the id or title with the user before deleting.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitleDelete,
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(true),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpDelete)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "cleanup_documents",
		Title:       toolTitleCleanup,
		Description: "Permanently delete expired documents and/or documents older than older_than_days. Confirm the age window with the user before cleaning up.",
		Annotations: &mcp.ToolAnnotations{
			Title:           toolTitleCleanup,
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(true),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.mcpCleanup)

	// Stateless JSON responses need no session affinity or SSE buffering
	// through a reverse proxy; localhost protection is off because this
	// bearer-only endpoint sits behind a same-host proxy.
	opts := &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		DisableLocalhostProtection: true,
	}
	if s.cfg.MaxBody > 0 {
		opts.MaxRequestBodyBytes = s.cfg.MaxBody
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, opts)
	authOpts := &auth.RequireBearerTokenOptions{AllowMissingExpiration: true}
	if s.cfg.OIDC != nil {
		// A 401 teaches MCP clients which issuer to sign in with.
		authOpts.ResourceMetadataURL = strings.TrimRight(s.cfg.BaseURL, "/") + "/.well-known/oauth-protected-resource/mcp"
	}
	protected := auth.RequireBearerToken(s.verifyMCPToken, authOpts)(handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		protected.ServeHTTP(&bearerChallengeWriter{ResponseWriter: w}, r)
	})
}

// bearerChallengeWriter adds a bare Bearer challenge when the SDK rejects a
// request that carried no bearer token at all (RFC 6750 §3.1 allows it without
// an error code, but clients expect the WWW-Authenticate header).
type bearerChallengeWriter struct {
	http.ResponseWriter
}

func (w *bearerChallengeWriter) WriteHeader(code int) {
	if code == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *bearerChallengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) verifyMCPToken(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	// The static token is checked first so existing clients never touch the network.
	if s.cfg.APIToken != "" && crypto.EqualSecret(token, s.cfg.APIToken) {
		return &auth.TokenInfo{UserID: "mdart-api-token"}, nil
	}
	if s.cfg.OIDC != nil {
		sub, err := s.cfg.OIDC.verify(ctx, token)
		if err != nil {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: sub}, nil
	}
	if s.cfg.APIToken == "" {
		return nil, errors.New("server has no API token configured")
	}
	return nil, auth.ErrInvalidToken
}

func (s *Server) mcpPublish(_ context.Context, _ *mcp.CallToolRequest, in publishInput) (*mcp.CallToolResult, mcpDoc, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = render.ExtractTitle(in.Markdown)
		if title == "" {
			title = "Untitled"
		}
	}
	d, err := s.createDoc(createReq{Title: title, Markdown: in.Markdown, Password: in.Password, TTL: in.TTL})
	if err != nil {
		return nil, mcpDoc{}, err
	}
	return nil, s.mcpDocOf(d, false), nil
}

func (s *Server) mcpList(_ context.Context, _ *mcp.CallToolRequest, _ listInput) (*mcp.CallToolResult, listOutput, error) {
	metas, err := s.listDocs()
	if err != nil {
		return nil, listOutput{}, err
	}
	out := make([]mcpDoc, 0, len(metas))
	for _, m := range metas {
		out = append(out, mcpDocFromMeta(m, ""))
	}
	return nil, listOutput{Documents: out}, nil
}

func (s *Server) mcpGet(_ context.Context, _ *mcp.CallToolRequest, in getInput) (*mcp.CallToolResult, mcpDoc, error) {
	if in.Version != nil {
		d, rev, err := s.getDocRevision(in.ID, *in.Version)
		if err != nil {
			return nil, mcpDoc{}, err
		}
		out := s.mcpDocOf(d, false)
		out.Title = rev.Title
		out.Version = rev.Version
		out.Markdown = rev.Markdown
		return nil, out, nil
	}
	d, err := s.getDoc(in.ID)
	if err != nil {
		return nil, mcpDoc{}, err
	}
	return nil, s.mcpDocOf(d, in.IncludeContent), nil
}

func (s *Server) mcpListVersions(_ context.Context, _ *mcp.CallToolRequest, in idInput) (*mcp.CallToolResult, listVersionsOutput, error) {
	revs, err := s.listRevisions(in.ID)
	if err != nil {
		return nil, listVersionsOutput{}, err
	}
	out := make([]mcpRevision, 0, len(revs))
	for _, rev := range revs {
		out = append(out, mcpRevision{Version: rev.Version, Title: rev.Title, CreatedAt: rev.CreatedAt})
	}
	return nil, listVersionsOutput{Versions: out}, nil
}

func (s *Server) mcpUpdate(_ context.Context, _ *mcp.CallToolRequest, in updateInput) (*mcp.CallToolResult, mcpDoc, error) {
	if in.Title == nil && in.Markdown == nil && in.TTL == nil {
		return nil, mcpDoc{}, apiError(http.StatusBadRequest, "nothing to update: pass title, markdown, or ttl")
	}
	d, err := s.updateDoc(in.ID, updateReq{
		Title: in.Title, Markdown: in.Markdown, TTL: in.TTL, BaseVersion: in.BaseVersion,
	})
	if err != nil {
		return nil, mcpDoc{}, err
	}
	return nil, s.mcpDocOf(d, false), nil
}

func (s *Server) mcpRestore(_ context.Context, _ *mcp.CallToolRequest, in restoreInput) (*mcp.CallToolResult, mcpDoc, error) {
	d, err := s.restoreDoc(in.ID, in.Version)
	if err != nil {
		return nil, mcpDoc{}, err
	}
	return nil, s.mcpDocOf(d, false), nil
}

func (s *Server) mcpSetPassword(_ context.Context, _ *mcp.CallToolRequest, in passwordInput) (*mcp.CallToolResult, mcpDoc, error) {
	if in.Clear == (in.Password != "") {
		return nil, mcpDoc{}, apiError(http.StatusBadRequest, "pass password or set clear=true (not both)")
	}
	pw := in.Password
	if in.Clear {
		pw = ""
	}
	d, err := s.setDocPassword(in.ID, pw)
	if err != nil {
		return nil, mcpDoc{}, err
	}
	return nil, s.mcpDocOf(d, false), nil
}

func (s *Server) mcpRotate(_ context.Context, _ *mcp.CallToolRequest, in idInput) (*mcp.CallToolResult, mcpDoc, error) {
	d, err := s.rotateDoc(in.ID)
	if err != nil {
		return nil, mcpDoc{}, err
	}
	return nil, s.mcpDocOf(d, false), nil
}

func (s *Server) mcpDelete(_ context.Context, _ *mcp.CallToolRequest, in idInput) (*mcp.CallToolResult, deleteOutput, error) {
	if err := s.deleteDoc(in.ID); err != nil {
		return nil, deleteOutput{}, err
	}
	return nil, deleteOutput{Deleted: true}, nil
}

func (s *Server) mcpCleanup(_ context.Context, _ *mcp.CallToolRequest, in cleanupInput) (*mcp.CallToolResult, cleanupOutput, error) {
	if in.OlderThanDays < 0 {
		return nil, cleanupOutput{}, apiError(http.StatusBadRequest, "older_than_days must be positive")
	}
	if !in.Expired && in.OlderThanDays <= 0 {
		return nil, cleanupOutput{}, apiError(http.StatusBadRequest, "pass expired: true or older_than_days > 0")
	}
	n, err := s.cleanupDocs(cleanupReq{Expired: in.Expired, OlderThanDays: in.OlderThanDays})
	if err != nil {
		return nil, cleanupOutput{}, err
	}
	return nil, cleanupOutput{Deleted: n}, nil
}

func boolPtr(b bool) *bool { return &b }

package httpx

import (
	"errors"
	"net/http"
	"strings"

	"github.com/sethforprivacy/mdart/internal/crypto"
	"github.com/sethforprivacy/mdart/internal/store"
)

// apiErr is a client-safe error with the HTTP status the REST API would use.
// The REST handlers and MCP tools both translate it, so validation and error
// messages stay identical across the two surfaces.
type apiErr struct {
	status int
	msg    string
}

func (e apiErr) Error() string { return e.msg }

func apiError(status int, msg string) error { return apiErr{status: status, msg: msg} }

func writeAPIError(w http.ResponseWriter, err error) {
	var e apiErr
	if errors.As(err, &e) {
		jsonErr(w, e.status, e.msg)
		return
	}
	jsonErr(w, http.StatusInternalServerError, "internal error")
}

// listDocs returns metadata for every document, newest-first.
func (s *Server) listDocs() ([]docMeta, error) {
	docs, err := s.store.List()
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "list failed")
	}
	out := make([]docMeta, 0, len(docs))
	for _, d := range docs {
		out = append(out, metaOf(d, s.cfg.BaseURL))
	}
	return out, nil
}

// createDoc validates and stores a new document.
func (s *Server) createDoc(req createReq) (store.Doc, error) {
	if strings.TrimSpace(req.Markdown) == "" {
		return store.Doc{}, apiError(http.StatusBadRequest, "markdown is required")
	}
	if len(req.Title) > maxTitleLen {
		return store.Doc{}, apiError(http.StatusBadRequest, "title is too long")
	}
	now := s.now()
	exp, err := parseTTL(req.TTL, now)
	if err != nil {
		return store.Doc{}, apiError(http.StatusBadRequest, err.Error())
	}
	expUnix := int64(0)
	if !exp.IsZero() {
		expUnix = exp.Unix()
	}
	id := crypto.NormalizeID(req.ID)
	if id == "" {
		if id, err = crypto.NewID(); err != nil {
			return store.Doc{}, apiError(http.StatusInternalServerError, "id generation failed")
		}
	} else {
		if !crypto.ValidID(id) {
			return store.Doc{}, apiError(http.StatusBadRequest, "invalid id (use 1-64 chars: a-z, 0-9, -, _)")
		}
		if _, err := s.store.Get(id); err == nil {
			return store.Doc{}, apiError(http.StatusConflict, "id already exists")
		}
	}
	d := store.Doc{
		ID: id, Title: req.Title, Markdown: req.Markdown,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix(), ExpiresAt: expUnix,
	}
	if req.Password != "" {
		h, err := crypto.HashPassword(req.Password)
		if err != nil {
			return store.Doc{}, apiError(http.StatusBadRequest, "invalid password")
		}
		d.PasswordHash = h
	}
	if err := s.store.Create(d); err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "create failed")
	}
	d.Version = 1
	return d, nil
}

// docIDFromInput accepts a bare id or a /p/<id> URL and returns a normalized id.
func docIDFromInput(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.Index(s, "/p/"); idx >= 0 {
		s = s[idx+3:]
		if cut := strings.IndexAny(s, "/?#"); cut >= 0 {
			s = s[:cut]
		}
	}
	return crypto.NormalizeID(s)
}

// lookupDoc resolves an existing document or returns a 404 apiErr.
func (s *Server) lookupDoc(rawID string) (store.Doc, error) {
	id := docIDFromInput(rawID)
	if !crypto.ValidID(id) {
		return store.Doc{}, apiError(http.StatusNotFound, "document not found")
	}
	d, err := s.store.Get(id)
	if err != nil {
		return store.Doc{}, apiError(http.StatusNotFound, "document not found")
	}
	return d, nil
}

// getDoc returns an existing document, including its markdown.
func (s *Server) getDoc(rawID string) (store.Doc, error) {
	return s.lookupDoc(rawID)
}

// updateDoc applies partial metadata/content/password updates to a document.
func (s *Server) updateDoc(rawID string, req updateReq) (store.Doc, error) {
	d, err := s.lookupDoc(rawID)
	if err != nil {
		return store.Doc{}, err
	}
	if req.BaseVersion != nil {
		if *req.BaseVersion <= 0 {
			return store.Doc{}, apiError(http.StatusBadRequest, "baseVersion must be positive")
		}
		if *req.BaseVersion != d.Version {
			return store.Doc{}, apiError(http.StatusConflict, "version conflict")
		}
	}
	title, markdown := d.Title, d.Markdown
	expires := d.ExpiresAt
	if req.Title != nil {
		if len(*req.Title) > maxTitleLen {
			return store.Doc{}, apiError(http.StatusBadRequest, "title is too long")
		}
		title = *req.Title
	}
	if req.Markdown != nil {
		if strings.TrimSpace(*req.Markdown) == "" {
			return store.Doc{}, apiError(http.StatusBadRequest, "markdown is required")
		}
		markdown = *req.Markdown
	}
	if req.TTL != nil {
		exp, err := parseTTL(*req.TTL, s.now())
		if err != nil {
			return store.Doc{}, apiError(http.StatusBadRequest, err.Error())
		}
		expires = 0
		if !exp.IsZero() {
			expires = exp.Unix()
		}
	}
	// Hash password before writing so validation failures never leave a partial update.
	var newHash string
	if req.Password != nil && *req.Password != "" {
		h, err := crypto.HashPassword(*req.Password)
		if err != nil {
			return store.Doc{}, apiError(http.StatusBadRequest, "invalid password")
		}
		newHash = h
	}
	changedContent := title != d.Title || markdown != d.Markdown
	changedExpiry := expires != d.ExpiresAt
	if changedContent || changedExpiry {
		base := int64(0)
		if req.BaseVersion != nil {
			base = *req.BaseVersion
		}
		if err := s.store.Update(d.ID, title, markdown, expires, base); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return store.Doc{}, apiError(http.StatusConflict, "version conflict")
			}
			return store.Doc{}, apiError(http.StatusInternalServerError, "update failed")
		}
	}
	if req.Password != nil {
		if *req.Password == "" {
			if err := s.store.ClearPassword(d.ID); err != nil {
				return store.Doc{}, apiError(http.StatusInternalServerError, "update failed")
			}
		} else {
			if err := s.store.SetPassword(d.ID, newHash); err != nil {
				return store.Doc{}, apiError(http.StatusInternalServerError, "update failed")
			}
		}
	}
	d, err = s.store.Get(d.ID)
	if err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "update failed")
	}
	return d, nil
}

// listRevisions returns revision metadata for a document, newest first.
func (s *Server) listRevisions(rawID string) ([]store.Revision, error) {
	d, err := s.lookupDoc(rawID)
	if err != nil {
		return nil, err
	}
	revs, err := s.store.ListRevisions(d.ID)
	if err != nil {
		return nil, apiError(http.StatusInternalServerError, "list revisions failed")
	}
	return revs, nil
}

// getDocRevision returns head metadata plus one historical revision.
func (s *Server) getDocRevision(rawID string, version int64) (store.Doc, store.Revision, error) {
	if version <= 0 {
		return store.Doc{}, store.Revision{}, apiError(http.StatusBadRequest, "invalid version")
	}
	d, err := s.lookupDoc(rawID)
	if err != nil {
		return store.Doc{}, store.Revision{}, err
	}
	rev, err := s.store.GetRevision(d.ID, version)
	if errors.Is(err, store.ErrNotFound) {
		return store.Doc{}, store.Revision{}, apiError(http.StatusNotFound, "version not found")
	}
	if err != nil {
		return store.Doc{}, store.Revision{}, apiError(http.StatusInternalServerError, "get revision failed")
	}
	return d, rev, nil
}

// restoreDoc copies an old revision into a new head revision, preserving
// password and expiry metadata and immutable history.
func (s *Server) restoreDoc(rawID string, version int64) (store.Doc, error) {
	if version <= 0 {
		return store.Doc{}, apiError(http.StatusBadRequest, "version is required")
	}
	d, err := s.lookupDoc(rawID)
	if err != nil {
		return store.Doc{}, err
	}
	rev, err := s.store.GetRevision(d.ID, version)
	if errors.Is(err, store.ErrNotFound) {
		return store.Doc{}, apiError(http.StatusNotFound, "version not found")
	}
	if err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "restore failed")
	}
	if err := s.store.Update(d.ID, rev.Title, rev.Markdown, d.ExpiresAt, 0); err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "restore failed")
	}
	d, err = s.store.Get(d.ID)
	if err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "restore failed")
	}
	return d, nil
}

// setDocPassword sets or clears a document's password gate.
func (s *Server) setDocPassword(rawID, password string) (store.Doc, error) {
	d, err := s.lookupDoc(rawID)
	if err != nil {
		return store.Doc{}, err
	}
	if password == "" {
		if err := s.store.ClearPassword(d.ID); err != nil {
			return store.Doc{}, apiError(http.StatusInternalServerError, "update failed")
		}
	} else {
		h, err := crypto.HashPassword(password)
		if err != nil {
			return store.Doc{}, apiError(http.StatusBadRequest, "invalid password")
		}
		if err := s.store.SetPassword(d.ID, h); err != nil {
			return store.Doc{}, apiError(http.StatusInternalServerError, "update failed")
		}
	}
	d, err = s.store.Get(d.ID)
	if err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "update failed")
	}
	return d, nil
}

// deleteDoc removes a document by id/url.
func (s *Server) deleteDoc(rawID string) error {
	d, err := s.lookupDoc(rawID)
	if err != nil {
		return err
	}
	if err := s.store.Delete(d.ID); err != nil {
		return apiError(http.StatusNotFound, "document not found")
	}
	return nil
}

// rotateDoc moves a document to a fresh unguessable id.
func (s *Server) rotateDoc(rawID string) (store.Doc, error) {
	d, err := s.lookupDoc(rawID)
	if err != nil {
		return store.Doc{}, err
	}
	newID, err := crypto.NewID()
	if err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "id generation failed")
	}
	if err := s.store.Rotate(d.ID, newID); err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "rotate failed")
	}
	d, err = s.store.Get(newID)
	if err != nil {
		return store.Doc{}, apiError(http.StatusInternalServerError, "rotate failed")
	}
	return d, nil
}

// cleanupDocs deletes expired and/or old documents.
func (s *Server) cleanupDocs(req cleanupReq) (int64, error) {
	if req.OlderThanDays < 0 {
		return 0, apiError(http.StatusBadRequest, "olderThanDays must be positive")
	}
	now := s.now()
	var deleted int64
	if req.Expired {
		n, err := s.store.DeleteExpired(now)
		if err != nil {
			return 0, apiError(http.StatusInternalServerError, "cleanup failed")
		}
		deleted += n
	}
	if req.OlderThanDays > 0 {
		n, err := s.store.DeleteOlderThan(now.AddDate(0, 0, -req.OlderThanDays))
		if err != nil {
			return 0, apiError(http.StatusInternalServerError, "cleanup failed")
		}
		deleted += n
	}
	return deleted, nil
}

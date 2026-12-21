// Package store is the persistence layer for mdart. Documents live either in
// SQLite (default, pure Go via modernc.org/sqlite) or Postgres (pgx stdlib),
// chosen by MDART_DB_BACKEND.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotFound is returned when a document, version, or revision does not exist.
var ErrNotFound = errors.New("document not found")

// ErrConflict is returned when a conditional update's base version is stale.
var ErrConflict = errors.New("version conflict")

// Doc is a published markdown document (the current head).
type Doc struct {
	ID           string
	Title        string
	Markdown     string
	PasswordHash string // "" when the document is public
	CreatedAt    int64  // unix seconds
	UpdatedAt    int64  // unix seconds
	ExpiresAt    int64  // unix seconds; 0 means never
	ViewCount    int
	Version      int64 // current immutable content revision
}

// Revision is one immutable snapshot of a document's title and markdown.
type Revision struct {
	DocID     string
	Version   int64
	Title     string
	Markdown  string // omitted by ListRevisions
	CreatedAt int64  // unix seconds
}

// Expired reports whether the document has passed its expiry (if any).
func (d Doc) Expired(now time.Time) bool {
	return d.ExpiresAt > 0 && d.ExpiresAt <= now.Unix()
}

// Protected reports whether the document carries a password gate.
func (d Doc) Protected() bool { return d.PasswordHash != "" }

// Store is the persistence contract shared by the SQLite and Postgres backends.
type Store interface {
	Ping() error
	Create(Doc) error
	Get(string) (Doc, error)
	List() ([]Doc, error)
	Count() (int64, error)
	// Update writes the editable fields. When title or markdown changes it
	// appends a new immutable revision; baseVersion > 0 fails with ErrConflict
	// if the current head version differs.
	Update(id, title, markdown string, expiresAt, baseVersion int64) error
	ListRevisions(id string) ([]Revision, error)
	GetRevision(id string, version int64) (Revision, error)
	SetPassword(id, hash string) error
	ClearPassword(id string) error
	Rotate(oldID, newID string) error
	Touch(id string)
	Delete(id string) error
	DeleteExpired(now time.Time) (int64, error)
	DeleteOlderThan(cutoff time.Time) (int64, error)
	Close() error
}

// Config selects and configures a backend.
type Config struct {
	Backend     string // "sqlite" (default) or "postgres" (MDART_DB_BACKEND)
	DBPath      string // sqlite database file (MDART_DB)
	DatabaseURL string // postgres DSN (MDART_DATABASE_URL)
}

// Open opens the configured backend.
func Open(cfg Config) (Store, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Backend)) {
	case "", "sqlite":
		if cfg.DatabaseURL != "" {
			return nil, errors.New("sqlite backend (-db-backend sqlite / MDART_DB_BACKEND=sqlite) ignores MDART_DATABASE_URL; unset it or select postgres")
		}
		return openSQLite(cfg.DBPath)
	case "postgres":
		if cfg.DatabaseURL == "" {
			return nil, errors.New("postgres backend (-db-backend postgres / MDART_DB_BACKEND=postgres) requires MDART_DATABASE_URL")
		}
		return openPostgres(cfg.DatabaseURL)
	default:
		return nil, fmt.Errorf("unknown MDART_DB_BACKEND %q (use sqlite or postgres)", cfg.Backend)
	}
}

func scanDoc(row interface{ Scan(...any) error }) (Doc, error) {
	var d Doc
	err := row.Scan(&d.ID, &d.Title, &d.Markdown, &d.PasswordHash,
		&d.CreatedAt, &d.UpdatedAt, &d.ExpiresAt, &d.ViewCount, &d.Version)
	return d, err
}

func scanRevision(row interface{ Scan(...any) error }, withBody bool) (Revision, error) {
	var r Revision
	var err error
	if withBody {
		err = row.Scan(&r.DocID, &r.Version, &r.Title, &r.Markdown, &r.CreatedAt)
	} else {
		err = row.Scan(&r.DocID, &r.Version, &r.Title, &r.CreatedAt)
	}
	return r, err
}

func affected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

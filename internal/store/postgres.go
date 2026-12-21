package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

type postgres struct{ db *sql.DB }

const pgSchema = `
CREATE TABLE IF NOT EXISTS docs (
  id            TEXT PRIMARY KEY,
  title         TEXT NOT NULL DEFAULT '',
  markdown      TEXT NOT NULL,
  password_hash TEXT NOT NULL DEFAULT '',
  created_at    BIGINT NOT NULL,
  updated_at    BIGINT NOT NULL,
  expires_at    BIGINT NOT NULL DEFAULT 0,
  view_count    BIGINT NOT NULL DEFAULT 0,
  version       BIGINT NOT NULL DEFAULT 1
)`

const pgAlterVersion = `ALTER TABLE docs ADD COLUMN IF NOT EXISTS version BIGINT NOT NULL DEFAULT 1`

const pgRevisions = `
CREATE TABLE IF NOT EXISTS revisions (
  doc_id     TEXT NOT NULL,
  version    BIGINT NOT NULL,
  title      TEXT NOT NULL DEFAULT '',
  markdown   TEXT NOT NULL,
  created_at BIGINT NOT NULL,
  PRIMARY KEY (doc_id, version)
)`

const pgIndex = `CREATE INDEX IF NOT EXISTS idx_docs_created ON docs(created_at)`

const pgBackfillRevisions = `
INSERT INTO revisions (doc_id, version, title, markdown, created_at)
SELECT d.id, 1, d.title, d.markdown, d.created_at
FROM docs d
WHERE NOT EXISTS (SELECT 1 FROM revisions r WHERE r.doc_id = d.id)
`

const pgCols = `id, title, markdown, password_hash, created_at, updated_at, expires_at, view_count, version`
const pgMetaCols = `id, title, ''::text, password_hash, created_at, updated_at, expires_at, view_count, version`

// postgresDSN adds bounded connect/statement timeouts unless the operator set
// them, so a hung database cannot hold requests open indefinitely.
func postgresDSN(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// url.Error's message embeds the raw DSN, which carries the password.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return "", fmt.Errorf("parse MDART_DATABASE_URL: %v", err)
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return "", errors.New("MDART_DATABASE_URL must be a postgres:// or postgresql:// URL")
	}
	q := u.Query()
	// shortcut: database/sql, not pgxpool, so pool_* would become a bad startup GUC.
	for k := range q {
		if strings.HasPrefix(k, "pool_") {
			q.Del(k)
		}
	}
	if q.Get("connect_timeout") == "" {
		q.Set("connect_timeout", "5")
	}
	if q.Get("statement_timeout") == "" {
		q.Set("statement_timeout", "10s")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func openPostgres(raw string) (Store, error) {
	dsn, err := postgresDSN(raw)
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres DSN: %w", err)
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	for _, ddl := range []string{pgSchema, pgAlterVersion, pgRevisions, pgIndex, pgBackfillRevisions} {
		if _, err := db.Exec(ddl); err != nil {
			db.Close()
			return nil, fmt.Errorf("init postgres: %w", err)
		}
	}
	return &postgres{db: db}, nil
}

// Ping reports whether the database is reachable.
func (s *postgres) Ping() error { return s.db.Ping() }

// Close closes the underlying database.
func (s *postgres) Close() error { return s.db.Close() }

// Count returns the number of stored documents.
func (s *postgres) Count() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COUNT(*) FROM docs`).Scan(&n)
	return n, err
}

// Create inserts a new document and its first immutable revision.
func (s *postgres) Create(d Doc) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	const version = int64(1)
	if _, err := tx.Exec(
		`INSERT INTO docs (`+pgCols+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		d.ID, d.Title, d.Markdown, d.PasswordHash,
		d.CreatedAt, d.UpdatedAt, d.ExpiresAt, d.ViewCount, version); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO revisions (doc_id, version, title, markdown, created_at) VALUES ($1,$2,$3,$4,$5)`,
		d.ID, version, d.Title, d.Markdown, d.CreatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

// Get returns the document with the given id.
func (s *postgres) Get(id string) (Doc, error) {
	row := s.db.QueryRow(`SELECT `+pgCols+` FROM docs WHERE id = $1`, id)
	d, err := scanDoc(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Doc{}, ErrNotFound
	}
	return d, err
}

// List returns metadata for all documents ordered newest-first (omitting markdown bodies).
func (s *postgres) List() ([]Doc, error) {
	rows, err := s.db.Query(`SELECT ` + pgMetaCols + ` FROM docs ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		d, err := scanDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Update replaces the editable fields of a document (title, markdown, expiry).
// Title/markdown changes append a new revision; metadata-only changes do not.
func (s *postgres) Update(id, title, markdown string, expiresAt, baseVersion int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var curTitle, curMarkdown string
	var curVersion int64
	err = tx.QueryRow(`SELECT title, markdown, version FROM docs WHERE id = $1 FOR UPDATE`, id).
		Scan(&curTitle, &curMarkdown, &curVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if baseVersion > 0 && baseVersion != curVersion {
		return ErrConflict
	}
	now := time.Now().Unix()
	newVersion := curVersion
	if title != curTitle || markdown != curMarkdown {
		newVersion = curVersion + 1
		if _, err := tx.Exec(
			`INSERT INTO revisions (doc_id, version, title, markdown, created_at) VALUES ($1,$2,$3,$4,$5)`,
			id, newVersion, title, markdown, now); err != nil {
			return err
		}
	}
	res, err := tx.Exec(
		`UPDATE docs SET title=$1, markdown=$2, expires_at=$3, updated_at=$4, version=$5 WHERE id=$6`,
		title, markdown, expiresAt, now, newVersion, id)
	if err != nil {
		return err
	}
	if err := affected(res); err != nil {
		return err
	}
	return tx.Commit()
}

// ListRevisions returns revision metadata for a document, newest first.
func (s *postgres) ListRevisions(id string) ([]Revision, error) {
	rows, err := s.db.Query(
		`SELECT doc_id, version, title, created_at FROM revisions WHERE doc_id = $1 ORDER BY version DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		r, err := scanRevision(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRevision returns one immutable revision, including its markdown.
func (s *postgres) GetRevision(id string, version int64) (Revision, error) {
	row := s.db.QueryRow(
		`SELECT doc_id, version, title, markdown, created_at FROM revisions WHERE doc_id = $1 AND version = $2`,
		id, version)
	r, err := scanRevision(row, true)
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, ErrNotFound
	}
	return r, err
}

// SetPassword installs (or replaces) the password gate hash.
func (s *postgres) SetPassword(id, hash string) error {
	res, err := s.db.Exec(`UPDATE docs SET password_hash=$1, updated_at=$2 WHERE id=$3`,
		hash, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// ClearPassword removes the password gate.
func (s *postgres) ClearPassword(id string) error {
	res, err := s.db.Exec(`UPDATE docs SET password_hash='', updated_at=$1 WHERE id=$2`,
		time.Now().Unix(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// Rotate moves a document and its revision history to a new id.
func (s *postgres) Rotate(oldID, newID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`UPDATE docs SET id=$1, updated_at=$2 WHERE id=$3`,
		newID, time.Now().Unix(), oldID)
	if err != nil {
		return err
	}
	if err := affected(res); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE revisions SET doc_id=$1 WHERE doc_id=$2`, newID, oldID); err != nil {
		return err
	}
	return tx.Commit()
}

// Touch increments the view counter.
func (s *postgres) Touch(id string) {
	_, _ = s.db.Exec(`UPDATE docs SET view_count = view_count + 1 WHERE id = $1`, id)
}

// Delete removes a document and its revision history.
func (s *postgres) Delete(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`DELETE FROM docs WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if err := affected(res); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM revisions WHERE doc_id = $1`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteExpired removes every document whose expiry has passed. Returns count.
func (s *postgres) DeleteExpired(now time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	nowUnix := now.Unix()
	if _, err := tx.Exec(
		`DELETE FROM revisions WHERE doc_id IN (SELECT id FROM docs WHERE expires_at > 0 AND expires_at <= $1)`,
		nowUnix); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM docs WHERE expires_at > 0 AND expires_at <= $1`, nowUnix)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteOlderThan removes documents created before cutoff. Returns count.
func (s *postgres) DeleteOlderThan(cutoff time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	cutUnix := cutoff.Unix()
	if _, err := tx.Exec(
		`DELETE FROM revisions WHERE doc_id IN (SELECT id FROM docs WHERE created_at < $1)`,
		cutUnix); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM docs WHERE created_at < $1`, cutUnix)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

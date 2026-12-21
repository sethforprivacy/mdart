package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type sqlite struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS docs (
  id            TEXT PRIMARY KEY,
  title         TEXT NOT NULL DEFAULT '',
  markdown      TEXT NOT NULL,
  password_hash TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL,
  expires_at    INTEGER NOT NULL DEFAULT 0,
  view_count    INTEGER NOT NULL DEFAULT 0,
  version       INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS idx_docs_created ON docs(created_at);
CREATE TABLE IF NOT EXISTS revisions (
  doc_id     TEXT NOT NULL,
  version    INTEGER NOT NULL,
  title      TEXT NOT NULL DEFAULT '',
  markdown   TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (doc_id, version)
);
`

const backfillRevisions = `
INSERT INTO revisions (doc_id, version, title, markdown, created_at)
SELECT d.id, 1, d.title, d.markdown, d.created_at
FROM docs d
WHERE NOT EXISTS (SELECT 1 FROM revisions r WHERE r.doc_id = d.id)
`

const cols = `id, title, markdown, password_hash, created_at, updated_at, expires_at, view_count, version`
const metaCols = `id, title, '', password_hash, created_at, updated_at, expires_at, view_count, version`

// openSQLite opens (creating if needed) the database at path and runs the schema.
func openSQLite(path string) (Store, error) {
	if path != "" && path != ":memory:" && !strings.HasPrefix(path, "file:") {
		// Pre-create with 0600 so published docs and password hashes are not world-readable.
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open sqlite file: %w", err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("close sqlite file: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Keep one persistent connection so per-connection pragmas stay active and
	// writes serialize cleanly via WAL + busy_timeout.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	db.SetConnMaxIdleTime(0)
	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA synchronous=NORMAL",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("pragma %q: %w", pragma, err)
		}
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	if err := ensureSQLiteVersionColumn(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(backfillRevisions); err != nil {
		db.Close()
		return nil, fmt.Errorf("backfill revisions: %w", err)
	}
	return &sqlite{db: db}, nil
}

// ensureSQLiteVersionColumn adds docs.version to databases created before
// version history existed. CREATE TABLE IF NOT EXISTS leaves old tables alone.
func ensureSQLiteVersionColumn(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(docs)`)
	if err != nil {
		return fmt.Errorf("inspect docs table: %w", err)
	}
	found := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("inspect docs table: %w", err)
		}
		if name == "version" {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("inspect docs table: %w", err)
	}
	rows.Close()
	if found {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE docs ADD COLUMN version INTEGER NOT NULL DEFAULT 1`); err != nil {
		return fmt.Errorf("add docs.version: %w", err)
	}
	return nil
}

// Ping reports whether the database is reachable.
func (s *sqlite) Ping() error { return s.db.Ping() }

// Close closes the underlying database.
func (s *sqlite) Close() error { return s.db.Close() }

// Count returns the number of stored documents.
func (s *sqlite) Count() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COUNT(*) FROM docs`).Scan(&n)
	return n, err
}

// Create inserts a new document and its first immutable revision.
func (s *sqlite) Create(d Doc) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	const version = int64(1)
	if _, err := tx.Exec(
		`INSERT INTO docs (`+cols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		d.ID, d.Title, d.Markdown, d.PasswordHash,
		d.CreatedAt, d.UpdatedAt, d.ExpiresAt, d.ViewCount, version); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT INTO revisions (doc_id, version, title, markdown, created_at) VALUES (?,?,?,?,?)`,
		d.ID, version, d.Title, d.Markdown, d.CreatedAt); err != nil {
		return err
	}
	return tx.Commit()
}

// Get returns the document with the given id.
func (s *sqlite) Get(id string) (Doc, error) {
	row := s.db.QueryRow(`SELECT `+cols+` FROM docs WHERE id = ?`, id)
	d, err := scanDoc(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Doc{}, ErrNotFound
	}
	return d, err
}

// List returns metadata for all documents ordered newest-first (omitting markdown bodies).
func (s *sqlite) List() ([]Doc, error) {
	rows, err := s.db.Query(`SELECT ` + metaCols + ` FROM docs ORDER BY created_at DESC, id DESC`)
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
func (s *sqlite) Update(id, title, markdown string, expiresAt, baseVersion int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var curTitle, curMarkdown string
	var curVersion int64
	err = tx.QueryRow(`SELECT title, markdown, version FROM docs WHERE id = ?`, id).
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
			`INSERT INTO revisions (doc_id, version, title, markdown, created_at) VALUES (?,?,?,?,?)`,
			id, newVersion, title, markdown, now); err != nil {
			return err
		}
	}
	res, err := tx.Exec(
		`UPDATE docs SET title=?, markdown=?, expires_at=?, updated_at=?, version=? WHERE id=?`,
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
func (s *sqlite) ListRevisions(id string) ([]Revision, error) {
	rows, err := s.db.Query(
		`SELECT doc_id, version, title, created_at FROM revisions WHERE doc_id = ? ORDER BY version DESC`, id)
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
func (s *sqlite) GetRevision(id string, version int64) (Revision, error) {
	row := s.db.QueryRow(
		`SELECT doc_id, version, title, markdown, created_at FROM revisions WHERE doc_id = ? AND version = ?`,
		id, version)
	r, err := scanRevision(row, true)
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, ErrNotFound
	}
	return r, err
}

// SetPassword installs (or replaces) the password gate hash.
func (s *sqlite) SetPassword(id, hash string) error {
	res, err := s.db.Exec(`UPDATE docs SET password_hash=?, updated_at=? WHERE id=?`,
		hash, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// ClearPassword removes the password gate.
func (s *sqlite) ClearPassword(id string) error {
	res, err := s.db.Exec(`UPDATE docs SET password_hash='', updated_at=? WHERE id=?`,
		time.Now().Unix(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// Rotate moves a document and its revision history to a new id.
func (s *sqlite) Rotate(oldID, newID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`UPDATE docs SET id=?, updated_at=? WHERE id=?`,
		newID, time.Now().Unix(), oldID)
	if err != nil {
		return err
	}
	if err := affected(res); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE revisions SET doc_id=? WHERE doc_id=?`, newID, oldID); err != nil {
		return err
	}
	return tx.Commit()
}

// Touch increments the view counter.
func (s *sqlite) Touch(id string) {
	_, _ = s.db.Exec(`UPDATE docs SET view_count = view_count + 1 WHERE id = ?`, id)
}

// Delete removes a document and its revision history.
func (s *sqlite) Delete(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`DELETE FROM docs WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if err := affected(res); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM revisions WHERE doc_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteExpired removes every document whose expiry has passed. Returns count.
func (s *sqlite) DeleteExpired(now time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	nowUnix := now.Unix()
	if _, err := tx.Exec(
		`DELETE FROM revisions WHERE doc_id IN (SELECT id FROM docs WHERE expires_at > 0 AND expires_at <= ?)`,
		nowUnix); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM docs WHERE expires_at > 0 AND expires_at <= ?`, nowUnix)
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
func (s *sqlite) DeleteOlderThan(cutoff time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	cutUnix := cutoff.Unix()
	if _, err := tx.Exec(
		`DELETE FROM revisions WHERE doc_id IN (SELECT id FROM docs WHERE created_at < ?)`,
		cutUnix); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM docs WHERE created_at < ?`, cutUnix)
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

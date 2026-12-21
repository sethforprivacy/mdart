package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreLifecycleAndFileMode(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mdart.db")
	st, err := Open(Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("db file mode = %o, want 0600", mode)
	}

	now := time.Now().Unix()
	d := Doc{
		ID:        "doc1",
		Title:     "Hello",
		Markdown:  "# Hello\n\nSecret body",
		CreatedAt: now - 3600,
		UpdatedAt: now - 3600,
		ExpiresAt: now - 10,
	}
	if err := st.Create(d); err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, err := st.Get("doc1")
	if err != nil || got.Markdown != d.Markdown {
		t.Fatalf("Get: %v, %+v", err, got)
	}

	list, err := st.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("List: %v, len=%d", err, len(list))
	}
	if list[0].Markdown != "" {
		t.Fatalf("List should omit markdown bodies, got %q", list[0].Markdown)
	}

	st.Touch("doc1")
	got, _ = st.Get("doc1")
	if got.ViewCount != 1 {
		t.Fatalf("ViewCount = %d, want 1", got.ViewCount)
	}

	if err := st.SetPassword("doc1", "salt:hash"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if err := st.Rotate("doc1", "doc2"); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if _, err := st.Get("doc1"); err != ErrNotFound {
		t.Fatalf("old id still exists: %v", err)
	}

	n, err := st.DeleteExpired(time.Now())
	if err != nil || n != 1 {
		t.Fatalf("DeleteExpired: n=%d err=%v", n, err)
	}
}

func TestStoreCRUDOrderingAndCleanup(t *testing.T) {
	st, err := Open(Config{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	base := time.Now().Unix()
	docs := []Doc{
		{ID: "a", Title: "A", Markdown: "aa", CreatedAt: base - 200, UpdatedAt: base - 200},
		{ID: "b", Title: "B", Markdown: "bb", CreatedAt: base - 100, UpdatedAt: base - 100},
		{ID: "c", Title: "C", Markdown: "cc", CreatedAt: base - 300, UpdatedAt: base - 300, ExpiresAt: base - 50},
	}
	for _, d := range docs {
		if err := st.Create(d); err != nil {
			t.Fatalf("Create %s: %v", d.ID, err)
		}
	}
	if _, err := st.Get("missing"); err != ErrNotFound {
		t.Fatalf("Get missing = %v, want ErrNotFound", err)
	}

	// List is newest-first and omits markdown.
	list, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 || list[0].ID != "b" || list[1].ID != "a" || list[2].ID != "c" {
		t.Fatalf("List order = %+v", list)
	}
	for _, d := range list {
		if d.Markdown != "" {
			t.Errorf("List included markdown for %s", d.ID)
		}
	}
	if list[0].Protected() {
		t.Error("list doc unexpectedly protected")
	}

	// Expired/Protected helpers and Update.
	got, _ := st.Get("c")
	if !got.Expired(time.Unix(base-40, 0)) || got.Expired(time.Unix(base-60, 0)) || got.Protected() {
		t.Errorf("Doc helpers mismatch: expired=%v protected=%v", got.Expired(time.Unix(base-40, 0)), got.Protected())
	}
	if err := st.Update("a", "A2", "new markdown", base+500, 0); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, _ = st.Get("a")
	if got.Title != "A2" || got.Markdown != "new markdown" || got.ExpiresAt != base+500 {
		t.Errorf("Update result = %+v", got)
	}
	if err := st.Update("missing", "x", "y", 0, 0); err != ErrNotFound {
		t.Errorf("Update missing = %v", err)
	}

	// Password set/clear.
	if err := st.SetPassword("a", "hash"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	got, _ = st.Get("a")
	if !got.Protected() {
		t.Error("SetPassword did not mark doc protected")
	}
	if err := st.ClearPassword("a"); err != nil {
		t.Fatalf("ClearPassword: %v", err)
	}
	got, _ = st.Get("a")
	if got.Protected() {
		t.Error("ClearPassword left doc protected")
	}
	if err := st.ClearPassword("missing"); err != ErrNotFound {
		t.Errorf("ClearPassword missing = %v", err)
	}

	// Touch increments views.
	st.Touch("a")
	st.Touch("a")
	got, _ = st.Get("a")
	if got.ViewCount != 2 {
		t.Errorf("ViewCount = %d, want 2", got.ViewCount)
	}

	// Rotate moves the row and fails if the target id already exists.
	if err := st.Rotate("a", "a2"); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if _, err := st.Get("a"); err != ErrNotFound {
		t.Errorf("old id after rotate = %v", err)
	}
	if err := st.Rotate("a2", "b"); err == nil {
		t.Error("Rotate onto existing id succeeded")
	}

	// Delete and delete missing.
	if err := st.Delete("a2"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := st.Delete("a2"); err != ErrNotFound {
		t.Errorf("Delete missing = %v", err)
	}

	// Cleanup expired/older-than.
	n, err := st.DeleteExpired(time.Unix(base, 0))
	if err != nil || n != 1 {
		t.Errorf("DeleteExpired = %d, %v; want 1", n, err)
	}
	n, err = st.DeleteOlderThan(time.Unix(base-150, 0))
	if err != nil || n != 0 {
		t.Errorf("DeleteOlderThan = %d, %v; want 0 (b is newer)", n, err)
	}
	// a was deleted, b created at base-100, c expired+deleted.
	n, err = st.DeleteOlderThan(time.Unix(base-50, 0))
	if err != nil || n != 1 {
		t.Errorf("DeleteOlderThan = %d, %v; want 1", n, err)
	}

	// Open fails clearly when the parent directory is missing.
	if _, err := Open(Config{DBPath: filepath.Join(t.TempDir(), "nope", "mdart.db")}); err == nil {
		t.Error("Open in missing directory succeeded")
	}
}

func TestSQLiteLegacyMigrationAndBackfill(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy: %v", err)
	}
	const legacySchema = `CREATE TABLE docs (
  id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', markdown TEXT NOT NULL,
  password_hash TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL, expires_at INTEGER NOT NULL DEFAULT 0,
  view_count INTEGER NOT NULL DEFAULT 0)`
	if _, err := db.Exec(legacySchema); err != nil {
		t.Fatalf("legacy schema: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO docs (id,title,markdown,created_at,updated_at) VALUES ('old','Old','legacy body',100,100)`); err != nil {
		t.Fatalf("legacy insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("Open migrated: %v", err)
	}
	got, err := st.Get("old")
	if err != nil || got.Version != 1 || got.Markdown != "legacy body" {
		t.Fatalf("migrated doc = %+v, %v", got, err)
	}
	revs, err := st.ListRevisions("old")
	if err != nil || len(revs) != 1 || revs[0].Version != 1 || revs[0].Title != "Old" {
		t.Fatalf("backfilled revisions = %+v, %v", revs, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopening must not duplicate the backfilled revision.
	st, err = Open(Config{DBPath: dbPath})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()
	revs, err = st.ListRevisions("old")
	if err != nil || len(revs) != 1 {
		t.Fatalf("reopen revisions = %+v, %v", revs, err)
	}
}

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync"
	"testing"
)

// A driver whose rows fail to scan proves List aborts instead of returning
// a partial result: schema drift must not look like success.
var registerBadRows sync.Once

const badRowsDriver = "mdart_bad_rows"

type badRows struct{}

func (badRows) Open(string) (driver.Conn, error) { return badConn{}, nil }

type badConn struct{}

func (badConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("no prepared statements") }
func (badConn) Close() error                        { return nil }
func (badConn) Begin() (driver.Tx, error)           { return nil, errors.New("no transactions") }
func (badConn) QueryContext(
	context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &unscannableRows{}, nil
}

type unscannableRows struct{ sent bool }

func (r *unscannableRows) Columns() []string { return make([]string, 9) }
func (r *unscannableRows) Close() error      { return nil }
func (r *unscannableRows) Next(dest []driver.Value) error {
	if r.sent {
		return io.EOF
	}
	r.sent = true
	dest[0], dest[1], dest[2], dest[3] = "id", "title", "", ""
	dest[4], dest[5], dest[6] = int64(0), int64(0), int64(0)
	dest[7] = "not-a-number" // fails the scan into Doc.ViewCount
	dest[8] = int64(1)
	return nil
}

func TestListFailsOnUnscannableRow(t *testing.T) {
	registerBadRows.Do(func() { sql.Register(badRowsDriver, badRows{}) })
	db, err := sql.Open(badRowsDriver, "")
	if err != nil {
		t.Fatalf("open fake: %v", err)
	}
	defer db.Close()
	for name, st := range map[string]Store{
		"sqlite":   &sqlite{db: db},
		"postgres": &postgres{db: db},
	} {
		if _, err := st.List(); err == nil {
			t.Fatalf("%s List with an unscannable row = nil, want error", name)
		}
	}
}

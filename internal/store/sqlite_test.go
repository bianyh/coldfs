package store

import (
	"database/sql"
	"testing"

	"github.com/mattn/go-sqlite3"
)

func TestSQLiteConnectionPolicy(t *testing.T) {
	s := fresh(t)
	snapshot, err := Inspect(s.Dir)
	must(t, err)
	defer snapshot.Close()
	for _, db := range []*sql.DB{s.db, snapshot.db} {
		var conns []*sql.Conn
		for range 5 {
			conn, err := db.Conn(t.Context())
			must(t, err)
			conns = append(conns, conn)
			for pragma, want := range map[string]int{"trusted_schema": 0, "cell_size_check": 1, "foreign_keys": 1, "synchronous": 2} {
				var got int
				must(t, conn.QueryRowContext(t.Context(), "PRAGMA "+pragma).Scan(&got))
				if got != want {
					t.Fatalf("%s=%d, want %d", pragma, got, want)
				}
			}
			must(t, conn.Raw(func(raw any) error {
				c := raw.(*sqlite3.SQLiteConn)
				if c.GetLimit(sqlite3.SQLITE_LIMIT_LENGTH) != 1<<20 || c.GetLimit(sqlite3.SQLITE_LIMIT_ATTACHED) != 1 {
					t.Fatal("SQLite limit mismatch")
				}
				return nil
			}))
		}
		for _, c := range conns {
			must(t, c.Close())
		}
	}
	version, _, source := sqlite3.Version()
	t.Logf("SQLite %s, source ID %s", version, source)
}

package store

import (
	"database/sql"

	"github.com/mattn/go-sqlite3"
)

const sqliteDriver = "coldfs-sqlite3"

// Apply connection-local protections on every pooled connection, including
// read-only status snapshots and VACUUM copies. The largest ColdFS data row
// holds one 128 KiB object. No public API accepts SQL or arbitrary filenames
// for SQLite attachments. VACUUM INTO needs one attached database slot.
func init() {
	sql.Register(sqliteDriver, &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
		conn.SetLimit(sqlite3.SQLITE_LIMIT_LENGTH, 1<<20)
		conn.SetLimit(sqlite3.SQLITE_LIMIT_SQL_LENGTH, 256<<10)
		conn.SetLimit(sqlite3.SQLITE_LIMIT_ATTACHED, 1)
		conn.SetLimit(sqlite3.SQLITE_LIMIT_TRIGGER_DEPTH, 32)
		_, err := conn.Exec("PRAGMA trusted_schema=OFF; PRAGMA cell_size_check=ON;", nil)
		return err
	}})
}

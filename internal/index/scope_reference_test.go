package index

import (
	"context"
	"testing"

	"github.com/mattn/go-sqlite3"
)

func TestSeenRangeResolutionDoesNotReadMessageBodies(t *testing.T) {
	db, _ := newIndex(t, []msg{{"user", "earlier evidence", 2}, {"assistant", "later evidence", 1}})
	db.sql.SetMaxOpenConns(1)
	conn, err := db.sql.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Raw(func(driver any) error {
		driver.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, table, column, database string) int {
			if op == sqlite3.SQLITE_READ && table == "messages" {
				switch column {
				case "content", "prose", "toolCalls", "toolResults":
					return sqlite3.SQLITE_DENY
				}
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	})
	if closeErr := conn.Close(); err != nil || closeErr != nil {
		t.Fatalf("authorizer setup: %v %v", err, closeErr)
	}
	prepared, err := db.prepareScope(QueryScope{ExcludedRanges: []IDRange{{StartID: "session-a-0", EndID: "session-a-1"}}})
	if err != nil || len(prepared.ranges) != 1 {
		t.Fatalf("seen range resolution unnecessarily read full message bodies: %v %+v", err, prepared)
	}
}

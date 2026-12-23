package topology

import (
	"path/filepath"
	"testing"
)

// SQLite does not index a foreign key by itself, and deleting a parent row then scans
// the whole child table for it. topology_call_sites.enclosing_id had none, which made
// re-indexing one file cost a scan of every call site per symbol in it.
func TestSchema_EveryForeignKeyIsIndexed(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "topology.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`
		SELECT m.name, fk."from",
		       EXISTS (SELECT 1 FROM pragma_index_list(m.name) il
		                 JOIN pragma_index_info(il.name) ii
		                WHERE ii.seqno = 0 AND ii.name = fk."from" AND il.partial = 0)
		  FROM sqlite_master m JOIN pragma_foreign_key_list(m.name) fk
		 WHERE m.type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var table, column string
		var indexed bool
		if err := rows.Scan(&table, &column, &indexed); err != nil {
			t.Fatal(err)
		}
		seen++
		if !indexed {
			t.Errorf("%s.%s is a foreign key with no index leading with it", table, column)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen < 5 {
		t.Errorf("found %d foreign keys, want the schema's 5: the query no longer sees them", seen)
	}
}

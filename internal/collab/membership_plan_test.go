package collab

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The membership subquery ConversationSummaries runs is a disjunction over
// author_id, addressee_id and delivered_to_id. Every arm must be served by an
// index, or the whole OR falls back to a scan of every row, which on the
// daemon store is every bound thread on the machine (PR #742 review).
func TestMembershipPredicate_IsServedByIndexesOnTheDaemonStore(t *testing.T) {
	g := openScopeGlobal(t)
	ctx := context.Background()
	now := time.Now()
	for i := range 3000 { // a store with history: the planner chooses differently over an empty one
		if _, err := g.db.ExecContext(ctx, `INSERT INTO collab_rows (kind, author_session, author_id, body, path_globs,
			addressee, addressee_id, conversation_id, created_at, expires_at, namespace)
			VALUES (?, 'a', ?, 'b', '', 'c', ?, ?, ?, ?, ?)`,
			string(KindNote), fmt.Sprintf("sess-%d", i%97), fmt.Sprintf("sess-%d", i%89), fmt.Sprintf("conv-%d", i%300),
			now.UnixNano(), now.Add(time.Hour).UnixNano(), g.ns); err != nil {
			t.Fatal(err)
		}
	}
	member, args := membershipPredicate([]string{"sess-a", "sess-b"}, "")
	q := `EXPLAIN QUERY PLAN ` + memberThreadsSubquery + member
	rows, err := g.db.QueryContext(ctx, q, append([]any{string(KindNote), g.ns}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(plan, "\n")
	if strings.Contains(all, "SCAN collab_rows") || !strings.Contains(all, "MULTI-INDEX OR") {
		t.Errorf("the membership subquery is not served by indexes:\n%s", all)
	}
}

package intent

import (
	"strings"
	"testing"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

func TestSubmissionBoundariesAndNoTradeEffects(t *testing.T) {
	f := setup(t)
	for _, tc := range []struct{ name, input string }{
		{"empty", `{"items":[]}`},
		{"invalid second line", `{"items":[` + line + `,{}]}`},
		{"negative", strings.Replace(body, `"quantity":2`, `"quantity":-1`, 1)},
		{"blank unit", strings.Replace(body, "盒", "  ", 1)},
		{"self assignment", `{"assignee_id":7,"items":[` + line + `]}`},
		{"extra payload", body + `{}`},
		{"overflow", `{"group_id":9223372036854775808,"items":[` + line + `]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.call(t, "C23", 1, "", "", tc.input, 400)
		})
	}
	f.call(t, "C23", 1, "", "", `{"group_id":999,"items":[`+line+`]}`, 404)
	f.call(t, "C25", 1, "0", "", "", 400)
	f.call(t, "C25", 1, "999", "", "", 404)
	f.call(t, "C24", 1, "", "?page=0", "", 400)
	f.call(t, "A37", 90, "", "?status=bogus", "", 400)
	f.call(t, "A36", 0, "", "", "", 403)
	f.call(t, "C26", 1, "", "", "", 403)
	f.call(t, "C27", 7, "", "?assignee_id=8", "", 400)

	for _, table := range []string{"t_order", "t_payment", "t_purchase_plan"} {
		must(t, f.db.Exec("CREATE TABLE "+table+" (id INTEGER PRIMARY KEY)").Error)
	}
	sku := variant.SKU{SKUView: variant.SKUView{ID: 31, ProductID: 11, Available: 9}, Frozen: 1, Active: true}
	must(t, f.db.Create(&sku).Error)
	f.call(t, "C23", 1, "", "", `{"group_id":41,"items":[`+line+`]}`, 200)
	must(t, f.db.Model(&member.User{}).Where("id = 1").Update("blacklisted", true).Error)
	f.call(t, "C23", 1, "", "", body, 403)
	f.call(t, "C28", 7, "1", "", `{"version":1,"status":"completed","reason":"已回复"}`, 200)
	p := decode[page[Request]](t, f.call(t, "C24", 1, "", "?status=completed", "", 200))
	if p.Total != 1 || len(p.List) != 1 || p.List[0].Reason != "已回复" || len(p.List[0].Items) != 1 {
		t.Fatalf("blacklist prevented access to history: %+v", p)
	}
	f.call(t, "C25", 1, "1", "", "", 200)
	if p = decode[page[Request]](t, f.call(t, "C24", 2, "", "", "", 200)); p.Total != 0 {
		t.Fatalf("other user's history: %+v", p)
	}
	for _, table := range []string{"t_order", "t_payment", "t_purchase_plan", "t_stock_ledger"} {
		var n int64
		must(t, f.db.Table(table).Count(&n).Error)
		if n != 0 {
			t.Fatalf("unexpected rows in %s: %d", table, n)
		}
	}
	var after variant.SKU
	var g group.Group
	var item group.Item
	must(t, f.db.Take(&after, 31).Error)
	must(t, f.db.Take(&g, 41).Error)
	must(t, f.db.Where("group_id = 41").Take(&item).Error)
	if after.Available != 9 || after.Frozen != 1 || after.Version != sku.Version || g.TradeLocked ||
		item.ReservedQty != 0 || item.SoldQty != 0 {
		t.Fatal("intent changed inventory or group terms")
	}
}

func TestAuditFailureRollsBackAndConcurrentVersionWinsOnce(t *testing.T) {
	f := setup(t)
	f.call(t, "C23", 1, "", "", `{"group_id":41,"items":[`+line+`]}`, 200)
	must(t, f.db.Exec(`CREATE TRIGGER fail_audit BEFORE INSERT ON t_audit_log
		BEGIN SELECT RAISE(ABORT, 'audit failed'); END`).Error)
	f.call(t, "C23", 1, "", "", body, 500)
	f.call(t, "A38", 90, "1", "", `{"version":1,"assignee_id":0}`, 500)
	must(t, f.db.Exec("DROP TRIGGER fail_audit").Error)
	for _, model := range []any{&Request{}, &Item{}, &foundation.AuditLog{}} {
		var count int64
		must(t, f.db.Model(model).Count(&count).Error)
		if count != 1 {
			t.Fatalf("partial submission: %T count=%d", model, count)
		}
	}
	// The store's SQLite pool has one connection. Simultaneous clients still
	// need a version predicate to reject the later write to a nonterminal row.
	results := make(chan int, 2)
	go func() {
		results <- f.serve("A38", 90, "1", "", `{"version":1,"assignee_id":0}`).Code
	}()
	go func() {
		results <- f.serve("C28", 7, "1", "", `{"version":1,"status":"processing"}`).Code
	}()
	a, b := <-results, <-results
	if a != 200 && b != 200 || a != 409 && b != 409 && a != 403 && b != 403 {
		t.Fatalf("concurrent writes: %d, %d", a, b)
	}
	var logs int64
	must(t, f.db.Model(&foundation.AuditLog{}).Count(&logs).Error)
	r := decode[Request](t, f.call(t, "C25", 1, "1", "", "", 200))
	if logs != 2 || r.Version != 2 {
		t.Fatalf("logs=%d request=%+v", logs, r)
	}
}

func TestAssignedFreeTextRequiresLiveGrant(t *testing.T) {
	f := setup(t)
	f.call(t, "C23", 1, "", "", body, 200)
	f.call(t, "C23", 2, "", "", body, 200)
	f.call(t, "A38", 90, "1", "", `{"version":1,"assignee_id":7}`, 200)
	f.call(t, "A38", 90, "2", "", `{"version":1,"assignee_id":8}`, 200)
	p := decode[page[Summary]](t, f.call(t, "A37", 90, "", "", "", 200))
	if p.Total != 2 {
		t.Fatalf("admin merged unrelated assignees: %+v", p)
	}
	p = decode[page[Summary]](t, f.call(t, "C27", 7, "", "?group_id=0", "", 200))
	if p.Total != 1 || len(p.List) != 1 || p.List[0].Quantity != 2 || p.List[0].AssigneeID != 7 {
		t.Fatalf("assigned summary: %+v", p)
	}
	must(t, f.db.Model(&group.LeaderScope{}).Where("user_id = 7").Update("enabled", false).Error)
	f.call(t, "C25", 7, "1", "", "", 403)
	f.call(t, "C26", 7, "", "", "", 403)
	f.call(t, "C27", 7, "", "", "", 403)
	f.call(t, "C28", 7, "1", "", `{"version":2,"status":"completed"}`, 403)
	f.call(t, "A38", 90, "1", "", `{"version":2,"assignee_id":0,"status":"processing"}`, 200)
	f.call(t, "C25", 1, "1", "", "", 200)
}

func TestMySQLDialect(t *testing.T) {
	f := setup(t)
	pool, err := f.db.DB()
	must(t, err)
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool, SkipInitializeWithVersion: true}),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true})
	must(t, err)
	locked := db.Clauses(writeLock).Take(&Request{}, 1)
	must(t, locked.Error)
	if !strings.HasSuffix(locked.Statement.SQL.String(), "FOR UPDATE") {
		t.Fatalf("missing write lock: %s", locked.Statement.SQL.String())
	}
	shared := db.Clauses(readLock).Take(&member.User{}, 1)
	must(t, shared.Error)
	if !strings.HasSuffix(shared.Statement.SQL.String(), "FOR SHARE") {
		t.Fatalf("missing read lock: %s", shared.Statement.SQL.String())
	}
	q := summaryQuery(db, db.Model(&Request{}).Where("assignee_id = ?", 7)).Order("id").Find(&[]Summary{})
	must(t, q.Error)
	sql := q.Statement.SQL.String()
	if !strings.Contains(sql, "WHERE assignee_id = ?") || !strings.Contains(sql, "GROUP BY r.group_id, r.assignee_id, i.name, i.spec, i.unit") {
		t.Fatalf("summary SQL: %s", sql)
	}
}

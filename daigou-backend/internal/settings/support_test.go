package settings

import (
	"strings"
	"testing"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

const (
	adminFAQ      = "/admin/v1/faqs"
	publicFAQPath = "/api/v1/faqs"
	adminFeedback = "/admin/v1/feedbacks"
	userFeedback  = "/api/v1/feedbacks"
	publishedFAQ  = `{"category":"配送","question":" 在哪自提？ ","answer":"订单中查看","sort":2,"published":true}`
)

func TestFAQVisibilityPaginationAndVersion(t *testing.T) {
	f := setup(t)
	f.call(t, "POST", adminFAQ, `{"category":"配送","question":"草稿","answer":"暂不公开"}`, 200, nil)
	f.call(t, "POST", adminFAQ, publishedFAQ, 200, nil)
	f.call(t, "POST", adminFAQ, `{"category":"售后","question":"如何退款？","answer":"联系客服","published":true}`, 200, nil)
	f.call(t, "POST", adminFAQ, `{"category":"配送","question":" ","answer":"空"}`, 400, nil)
	f.call(t, "GET", publicFAQPath+"/1", "", 404, nil)
	f.call(t, "GET", publicFAQPath+"/0", "", 400, nil)
	f.call(t, "GET", publicFAQPath+"?page_size=101", "", 400, nil)
	var page struct {
		Total int   `json:"total"`
		List  []FAQ `json:"list"`
	}
	f.call(t, "GET", adminFAQ, "", 200, &page)
	if page.Total != 3 || len(page.List) != 3 || page.List[0].ID != 1 || page.List[1].ID != 3 {
		t.Fatalf("admin order: %+v", page)
	}
	f.call(t, "GET", publicFAQPath+"?page_size=1", "", 200, &page)
	if page.Total != 2 || len(page.List) != 1 || page.List[0].ID != 3 {
		t.Fatalf("public order: %+v", page)
	}
	f.call(t, "GET", publicFAQPath+"?category=配送", "", 200, &page)
	if page.Total != 1 || len(page.List) != 1 || page.List[0].ID != 2 {
		t.Fatalf("public filter: %+v", page)
	}
	var item FAQ
	f.call(t, "GET", publicFAQPath+"/2", "", 200, &item)
	if item.Question != "在哪自提？" || item.Version != 1 || !item.Published {
		t.Fatalf("detail: %+v", item)
	}
	const hide = `{"version":1,"category":"配送","question":"新问题","answer":"新答案","published":false,"sort":0}`
	f.call(t, "PUT", adminFAQ+"/2", hide, 200, &item)
	if item.Published || item.Version != 2 || item.Sort != 0 {
		t.Fatalf("zero values: %+v", item)
	}
	f.call(t, "GET", publicFAQPath+"/2", "", 404, nil)
	f.call(t, "PUT", adminFAQ+"/2", hide, 409, nil)
	f.call(t, "DELETE", adminFAQ+"/2?version=1", "", 409, nil)
	f.call(t, "DELETE", adminFAQ+"/2?version=2", "", 200, nil)
	f.call(t, "DELETE", adminFAQ+"/2?version=2", "", 404, nil)
	f.call(t, "DELETE", adminFAQ+"/3?version=1", "", 200, nil)
	f.call(t, "GET", publicFAQPath+"/3", "", 404, nil)
	f.call(t, "GET", adminFAQ, "", 200, &page)
	if page.Total != 1 || page.List[0].ID != 1 {
		t.Fatalf("deletion: %+v", page)
	}
}

func TestFeedbackIdentityAndSingleResolution(t *testing.T) {
	f := setup(t)
	f.call(t, "POST", userFeedback, `{"content":"匿名冒充","user_id":9}`, 400, nil)
	f.call(t, "POST", userFeedback, `{"content":"  "}`, 400, nil)
	var receipt FeedbackReceipt
	f.call(t, "POST", userFeedback, `{"content":" 请回电 "}`, 200, &receipt)
	if receipt.ID != 1 || receipt.Status != "pending" {
		t.Fatalf("receipt: %+v", receipt)
	}
	f.call(t, "GET", adminFeedback+"?status=unknown", "", 400, nil)
	f.call(t, "PATCH", adminFeedback+"/1", `{"result":" "}`, 400, nil)
	f.call(t, "PATCH", adminFeedback+"/1", `{"result":"已联系","handler_id":8}`, 400, nil)
	f.call(t, "PATCH", adminFeedback+"/9", `{"result":"已联系"}`, 404, nil)
	f.call(t, "PATCH", adminFeedback+"/1", `{"result":"已联系"}`, 200, nil)
	f.call(t, "PATCH", adminFeedback+"/1", `{"result":"覆盖"}`, 409, nil)
	var page struct {
		Total int        `json:"total"`
		List  []Feedback `json:"list"`
	}
	f.call(t, "GET", adminFeedback+"?status=pending", "", 200, &page)
	if page.Total != 0 {
		t.Fatalf("pending after resolution: %+v", page)
	}
	f.call(t, "GET", adminFeedback+"?status=handled", "", 200, &page)
	if page.Total != 1 || len(page.List) != 1 {
		t.Fatalf("handled: %+v", page)
	}
	row := page.List[0]
	if row.UserID != 13 || row.Content != "请回电" || row.HandlerID != 7 || row.HandledAt == nil || row.Result != "已联系" {
		t.Fatalf("lost attribution: %+v", row)
	}
	var logs []foundation.AuditLog
	if err := f.db.Order("id").Find(&logs).Error; err != nil || len(logs) != 2 ||
		logs[0].ActorType != "user" || logs[0].ActorID != 13 || logs[1].ActorType != "admin" || logs[1].ActorID != 7 ||
		logs[0].ObjectID != row.ID || logs[1].ObjectID != row.ID || strings.Contains(logs[0].AfterSummary, row.Content) ||
		strings.Contains(logs[1].AfterSummary, row.Result) {
		t.Fatalf("audit: %+v %v", logs, err)
	}
}

func TestFailedAuditRollsBackWrites(t *testing.T) {
	f := setup(t)
	f.call(t, "POST", userFeedback, `{"content":"待处理"}`, 200, nil)
	f.call(t, "POST", adminFAQ, publishedFAQ, 200, nil)
	if err := f.db.Migrator().DropTable(&foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	f.call(t, "PUT", rulesPath+"/orders_enabled", `{"version":0,"value":false}`, 500, nil)
	f.call(t, "PUT", "/admin/v1/customer-service", `{"version":0,"enabled":true,"service_entry":"4001234567"}`, 500, nil)
	f.call(t, "DELETE", adminFAQ+"/1?version=1", "", 500, nil)
	f.call(t, "GET", publicFAQPath+"/1", "", 200, nil)
	f.call(t, "POST", userFeedback, `{"content":"回滚"}`, 500, nil)
	f.call(t, "PATCH", adminFeedback+"/1", `{"result":"回滚"}`, 500, nil)
	var rows []Feedback
	if err := f.db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].HandledAt != nil || rows[0].Status != pending {
		t.Fatalf("uncommitted feedback: %+v %v", rows, err)
	}
	var count int64
	if err := f.db.Model(&foundation.SystemConfig{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("uncommitted versions: %d %v", count, err)
	}
}

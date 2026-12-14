// Package settings owns versioned business rules, customer support and feedback.
package settings

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
)

// Models excludes the shared system configuration and audit tables in foundation.
func Models() []any { return []any{&FAQ{}, &Feedback{}} }

// Routes uses the central router's A/C prefixes, authentication and RBAC checks.
func Routes() []endpoint.Route {
	return []endpoint.Route{
		{Code: "A88", Method: http.MethodGet, Path: "/system-configs", Name: "查看系统参数与影响范围", Handler: admin(getRules)},
		{Code: "A89", Method: http.MethodPut, Path: "/system-configs/:key", Name: "发布系统参数", Handler: admin(publishRules)},
		{Code: "A107", Method: http.MethodGet, Path: "/faqs", Name: "查看常见问题", Handler: admin(listFAQs)},
		{Code: "A108", Method: http.MethodPost, Path: "/faqs", Name: "新增常见问题", Handler: admin(createFAQ)},
		{Code: "A109", Method: http.MethodPut, Path: "/faqs/:id", Name: "编辑常见问题", Handler: admin(updateFAQ)},
		{Code: "A110", Method: http.MethodDelete, Path: "/faqs/:id", Name: "删除常见问题", Handler: admin(deleteFAQ)},
		{Code: "A111", Method: http.MethodGet, Path: "/feedbacks", Name: "查看用户反馈", Handler: admin(listFeedback)},
		{Code: "A112", Method: http.MethodPatch, Path: "/feedbacks/:id", Name: "处理用户反馈", Handler: admin(handleFeedback)},
		{Code: "A113", Method: http.MethodGet, Path: "/customer-service", Name: "查看客服配置", Handler: admin(getService)},
		{Code: "A114", Method: http.MethodPut, Path: "/customer-service", Name: "发布客服入口", Handler: admin(publishService)},
		{Code: "C56", Method: http.MethodGet, Path: "/customer-service", Name: "客服入口", Handler: publicService, Public: true},
		{Code: "C57", Method: http.MethodGet, Path: "/faqs", Name: "已发布常见问题", Handler: publicFAQs, Public: true},
		{Code: "C58", Method: http.MethodGet, Path: "/faqs/:id", Name: "常见问题详情", Handler: publicFAQ, Public: true},
		{Code: "C59", Method: http.MethodPost, Path: "/feedbacks", Name: "提交反馈", Handler: submitFeedback},
	}
}

func admin(next endpoint.Handler) endpoint.Handler {
	return func(c *gin.Context, db *gorm.DB) (any, error) {
		if c.GetUint64("admin_id") == 0 {
			return nil, endpoint.ErrForbidden
		}
		return next(c, db)
	}
}

func validText(s string, max int) bool {
	return s != "" && !strings.ContainsRune(s, 0) && utf8.RuneCountInString(s) <= max
}

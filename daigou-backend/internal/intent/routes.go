package intent

import (
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
)

func Routes() []endpoint.Route {
	return []endpoint.Route{
		{Code: "C23", Method: "POST", Path: "/purchase-requests", Name: "提交意向", Handler: submit},
		{Code: "C24", Method: "GET", Path: "/my/purchase-requests", Name: "我的意向", Handler: myList},
		{Code: "C25", Method: "GET", Path: "/purchase-requests/:id", Name: "意向明细与进度", Handler: detail},
		{Code: "C26", Method: "GET", Path: "/leader/purchase-requests", Name: "团长受理列表", Handler: leaderList},
		{Code: "C27", Method: "GET", Path: "/leader/purchase-request-summary", Name: "团长意向汇总", Handler: leaderSummary},
		{Code: "C28", Method: "PATCH", Path: "/purchase-requests/:id/progress", Name: "团长更新意向进度", Handler: leaderProgress},
		{Code: "A36", Method: "GET", Path: "/purchase-requests", Name: "查询意向及明细", Handler: adminList},
		{Code: "A37", Method: "GET", Path: "/purchase-request-summary", Name: "查询意向汇总", Handler: adminSummary},
		{Code: "A38", Method: "PATCH", Path: "/purchase-requests/:id/progress", Name: "分配及处理意向", Handler: adminProgress},
	}
}

// @Summary C24 分页查看我的意向和处理进度
// @Tags 小程序意向
// @Security UserBearer
// @Produce json
// @Param status query string false "进度" Enums(pending,processing,completed,rejected)
// @Param group_id query int false "团 ID，0 表示无团"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Request}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /api/v1/my/purchase-requests [get]
func myList(c *gin.Context, db *gorm.DB) (any, error) {
	return list(c, db, mine, false)
}

// @Summary C26 团长受理列表（仅实时授权范围）
// @Tags 小程序意向
// @Security UserBearer
// @Produce json
// @Param status query string false "进度" Enums(pending,processing,completed,rejected)
// @Param group_id query int false "团 ID，0 表示无团"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Request}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /api/v1/leader/purchase-requests [get]
func leaderList(c *gin.Context, db *gorm.DB) (any, error) {
	return list(c, db, leader, false)
}

// @Summary C27 团长按团、名称、规格及单位汇总授权意向
// @Tags 小程序意向
// @Security UserBearer
// @Produce json
// @Param status query string false "进度" Enums(pending,processing,completed,rejected)
// @Param group_id query int false "团 ID，0 表示无团"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Summary}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /api/v1/leader/purchase-request-summary [get]
func leaderSummary(c *gin.Context, db *gorm.DB) (any, error) {
	return list(c, db, leader, true)
}

// @Summary A36 意向和明细列表
// @Tags 后台意向
// @Security AdminBearer
// @Produce json
// @Param status query string false "进度" Enums(pending,processing,completed,rejected)
// @Param group_id query int false "团 ID，0 表示无团"
// @Param assignee_id query int false "受理团长 ID，0 表示未分配"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Request}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/purchase-requests [get]
func adminList(c *gin.Context, db *gorm.DB) (any, error) {
	return list(c, db, admin, false)
}

// @Summary A37 按团、受理人、名称、规格及单位汇总意向
// @Tags 后台意向
// @Security AdminBearer
// @Produce json
// @Param status query string false "进度" Enums(pending,processing,completed,rejected)
// @Param group_id query int false "团 ID，0 表示无团"
// @Param assignee_id query int false "受理团长 ID，0 表示未分配"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Summary}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/purchase-request-summary [get]
func adminSummary(c *gin.Context, db *gorm.DB) (any, error) {
	return list(c, db, admin, true)
}

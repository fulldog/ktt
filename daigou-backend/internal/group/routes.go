package group

import (
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
)

type service struct{ files *media.Service }

func Routes(files *media.Service) []endpoint.Route {
	if files == nil {
		files = media.New("", "")
	}
	s := service{files: files}
	return []endpoint.Route{
		{Code: "A123", Method: "GET", Path: "/users/:id/leader-scope", Name: "查询团长授权", Handler: getScope},
		{Code: "A124", Method: "PUT", Path: "/users/:id/leader-scope", Name: "设置团长授权", Handler: putScope},
		{Code: "A31", Method: "GET", Path: "/groups", Name: "查询代购团", Handler: s.adminList},
		{Code: "A32", Method: "POST", Path: "/groups", Name: "后台开团", Handler: adminCreate},
		{Code: "A33", Method: "GET", Path: "/groups/:id", Name: "查询团详情与判定", Handler: s.adminDetail},
		{Code: "A34", Method: "PUT", Path: "/groups/:id", Name: "编辑或移交代购团", Handler: adminUpdate},
		{Code: "A35", Method: "POST", Path: "/groups/:id/close", Name: "后台截单", Handler: adminClose},
		{Code: "C13", Method: "GET", Path: "/groups", Name: "搜索代购团", Handler: s.publicList, Public: true},
		{Code: "C16", Method: "GET", Path: "/groups/:id", Name: "查看代购团", Handler: s.publicDetail, Public: true},
		{Code: "C17", Method: "POST", Path: "/groups", Name: "团长开团", Handler: leaderCreate},
		{Code: "C18", Method: "PUT", Path: "/groups/:id", Name: "团长编辑本人团", Handler: leaderUpdate},
		{Code: "C19", Method: "POST", Path: "/groups/:id/close", Name: "团长截单", Handler: leaderClose},
		{Code: "C21", Method: "GET", Path: "/groups/:id/share", Name: "获取团分享卡片", Handler: s.share, Public: true},
	}
}

// @Summary A32 后台开团并指定获授权团长
// @Tags 后台代购团
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body GroupRequest true "指定 leader_id，不传 version；金额为分，时间为 RFC3339"
// @Success 200 {object} catalog.Response{data=Group}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/groups [post]
func adminCreate(c *gin.Context, db *gorm.DB) (any, error) { return save(c, db, true, false) }

// @Summary A34 全量编辑团或仅移交团长
// @Tags 后台代购团
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "团 ID"
// @Param body body GroupRequest true "必须传 version；只传 version 和 leader_id 时仅移交"
// @Success 200 {object} catalog.Response{data=Group}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/groups/{id} [put]
func adminUpdate(c *gin.Context, db *gorm.DB) (any, error) { return save(c, db, true, true) }

// @Summary A35 后台截单，等待交易核查
// @Tags 后台代购团
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "团 ID"
// @Param body body CloseRequest false "可选版本"
// @Success 200 {object} catalog.Response{data=Group}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/groups/{id}/close [post]
func adminClose(c *gin.Context, db *gorm.DB) (any, error) { return manualClose(c, db, true) }

// @Summary C17 按本人实时授权开团
// @Tags 小程序代购团
// @Security UserBearer
// @Accept json
// @Produce json
// @Param body body GroupRequest true "无需 leader_id 和 version；金额为分，时间为 RFC3339"
// @Success 200 {object} catalog.Response{data=Group}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/groups [post]
func leaderCreate(c *gin.Context, db *gorm.DB) (any, error) { return save(c, db, false, false) }

// @Summary C18 全量编辑本人尚无交易的报名中团
// @Tags 小程序代购团
// @Security UserBearer
// @Accept json
// @Produce json
// @Param id path int true "团 ID"
// @Param body body GroupRequest true "必须传 version，不可移交"
// @Success 200 {object} catalog.Response{data=Group}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/groups/{id} [put]
func leaderUpdate(c *gin.Context, db *gorm.DB) (any, error) { return save(c, db, false, true) }

// @Summary C19 团长手动截单
// @Tags 小程序代购团
// @Security UserBearer
// @Accept json
// @Produce json
// @Param id path int true "团 ID"
// @Param body body CloseRequest false "可选版本"
// @Success 200 {object} catalog.Response{data=Group}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/groups/{id}/close [post]
func leaderClose(c *gin.Context, db *gorm.DB) (any, error) { return manualClose(c, db, false) }

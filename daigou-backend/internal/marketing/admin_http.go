package marketing

import (
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
)

// @Summary A90 满件规则列表
// @Tags 营销管理
// @Security AdminBearer
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]DiscountRule}}
// @Router /admin/v1/discount-rules [get]
func adminRules(c *gin.Context, db *gorm.DB) (any, error) { return listRules(c, db, false) }

// @Summary A91 新增规则
// @Tags 营销管理
// @Security AdminBearer
// @Accept json
// @Param body body RuleRequest true "规则"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/discount-rules [post]
func createRule(c *gin.Context, db *gorm.DB) (any, error) {
	return writeConfig(c, db, "discount_rule", saveRule)
}

// @Summary A92 修改适用商品和折扣
// @Tags 营销管理
// @Security AdminBearer
// @Accept json
// @Param id path int true "规则 ID"
// @Param body body RuleRequest true "含当前版本的完整规则"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/discount-rules/{id} [put]
func updateRule(c *gin.Context, db *gorm.DB) (any, error) {
	return writeConfig(c, db, "discount_rule", saveRule)
}

// @Summary A93 停用规则
// @Tags 营销管理
// @Security AdminBearer
// @Param id path int true "规则 ID"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/discount-rules/{id} [delete]
func stopRule(c *gin.Context, db *gorm.DB) (any, error) {
	return disable(c, db, "discount_rule", &DiscountRule{})
}

// @Summary A94 券模板列表
// @Tags 营销管理
// @Security AdminBearer
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Coupon}}
// @Router /admin/v1/coupons [get]
func adminCoupons(c *gin.Context, db *gorm.DB) (any, error) { return listCoupons(c, db, false) }

// @Summary A95 新增券
// @Tags 营销管理
// @Security AdminBearer
// @Accept json
// @Param body body CouponRequest true "券模板"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/coupons [post]
func createCoupon(c *gin.Context, db *gorm.DB) (any, error) {
	return writeConfig(c, db, "coupon", saveCoupon)
}

// @Summary A96 修改券规则
// @Tags 营销管理
// @Security AdminBearer
// @Accept json
// @Param id path int true "券模板 ID"
// @Param body body CouponRequest true "含当前版本的完整模板"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/coupons/{id} [put]
func updateCoupon(c *gin.Context, db *gorm.DB) (any, error) {
	return writeConfig(c, db, "coupon", saveCoupon)
}

// @Summary A97 停止发放
// @Tags 营销管理
// @Security AdminBearer
// @Param id path int true "券模板 ID"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/coupons/{id} [delete]
func stopCoupon(c *gin.Context, db *gorm.DB) (any, error) { return disable(c, db, "coupon", &Coupon{}) }

// @Summary A98 活动列表
// @Tags 营销管理
// @Security AdminBearer
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Activity}}
// @Router /admin/v1/activities [get]
func adminActivities(c *gin.Context, db *gorm.DB) (any, error) { return listActivities(c, db, false) }

// @Summary A99 创建拼团或秒杀
// @Tags 营销管理
// @Security AdminBearer
// @Accept json
// @Param body body ActivityRequest true "活动及规格限量"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/activities [post]
func createActivity(c *gin.Context, db *gorm.DB) (any, error) {
	return writeConfig(c, db, "activity", saveActivity)
}

// @Summary A100 修改门槛、活动价、限额和时段
// @Tags 营销管理
// @Security AdminBearer
// @Accept json
// @Param id path int true "活动 ID"
// @Param body body ActivityRequest true "含当前版本的完整活动"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/activities/{id} [put]
func updateActivity(c *gin.Context, db *gorm.DB) (any, error) {
	return writeConfig(c, db, "activity", saveActivity)
}

// @Summary A101 结束活动
// @Tags 营销管理
// @Security AdminBearer
// @Param id path int true "活动 ID"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/activities/{id} [delete]
func stopActivity(c *gin.Context, db *gorm.DB) (any, error) {
	return disable(c, db, "activity", &Activity{})
}

// @Summary A102 兑换品列表
// @Tags 营销管理
// @Security AdminBearer
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]PointsGoods}}
// @Router /admin/v1/points-goods [get]
func adminGoods(c *gin.Context, db *gorm.DB) (any, error) {
	return catalog.Paginate(c, db.Model(&PointsGoods{}), &[]PointsGoods{})
}

// @Summary A103 创建券兑换品
// @Tags 营销管理
// @Security AdminBearer
// @Accept json
// @Param body body GoodsRequest true "兑换条件"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/points-goods [post]
func createGoods(c *gin.Context, db *gorm.DB) (any, error) {
	return writeConfig(c, db, "points_goods", saveGoods)
}

// @Summary A104 修改兑换条件
// @Tags 营销管理
// @Security AdminBearer
// @Accept json
// @Param id path int true "兑换品 ID"
// @Param body body GoodsRequest true "含当前版本的完整兑换条件"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/points-goods/{id} [put]
func updateGoods(c *gin.Context, db *gorm.DB) (any, error) {
	return writeConfig(c, db, "points_goods", saveGoods)
}

// @Summary A105 下架兑换品
// @Tags 营销管理
// @Security AdminBearer
// @Param id path int true "兑换品 ID"
// @Success 200 {object} catalog.Response{data=Result}
// @Router /admin/v1/points-goods/{id} [delete]
func stopGoods(c *gin.Context, db *gorm.DB) (any, error) {
	return disable(c, db, "points_goods", &PointsGoods{})
}

// @Summary A106 兑换记录
// @Tags 营销管理
// @Security AdminBearer
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]PointsExchange}}
// @Router /admin/v1/points-exchanges [get]
func exchanges(c *gin.Context, db *gorm.DB) (any, error) {
	return catalog.Paginate(c, db.Model(&PointsExchange{}).Order("created_at DESC"), &[]PointsExchange{})
}

package notify

import (
	"fmt"
	"regexp"
	"strconv"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

func Routes() []endpoint.Route {
	return []endpoint.Route{
		{Code: "C52", Method: "POST", Path: "/shop/subscription", Name: "订阅店铺", Handler: subscribe},
		{Code: "C53", Method: "GET", Path: "/shop/subscription", Name: "订阅状态", Handler: subscription},
		{Code: "C54", Method: "DELETE", Path: "/shop/subscription", Name: "退订店铺", Handler: unsubscribe},
		{Code: "C55", Method: "POST", Path: "/message-subscriptions", Name: "记录模板授权结果", Handler: grant},
		{Code: "A70", Method: "GET", Path: "/message-templates", Name: "模板列表", Handler: templates},
		{Code: "A71", Method: "POST", Path: "/message-templates", Name: "登记模板", Handler: createTemplate},
		{Code: "A72", Method: "PUT", Path: "/message-templates/:id", Name: "修改模板映射", Handler: updateTemplate},
		{Code: "A73", Method: "POST", Path: "/message-pushes", Name: "发起推送", Handler: broadcast},
		{Code: "A74", Method: "GET", Path: "/message-pushes", Name: "推送明细", Handler: records},
	}
}

var (
	lock            = clause.Locking{Strength: "UPDATE"}
	codePattern     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)
	templatePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	eventPattern    = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,96}$`)
)

func userAudit(c *gin.Context, tx *gorm.DB, object string, id uint64, action, before, after string) error {
	return tx.Create(&foundation.AuditLog{
		ActorType: "user", ActorID: c.GetUint64("user_id"), ObjectType: object, ObjectID: id,
		Action: action, BeforeSummary: before, AfterSummary: after, TraceID: c.Writer.Header().Get(response.TraceHeader),
	}).Error
}

// @Summary C52 订阅店铺
// @Tags 订阅通知
// @Security UserBearer
// @Produce json
// @Success 200 {object} catalog.Response{data=ShopSubscription}
// @Router /api/v1/shop/subscription [post]
func subscribe(c *gin.Context, db *gorm.DB) (any, error) {
	return setSubscription(c, db, true)
}

// @Summary C54 退订店铺
// @Tags 订阅通知
// @Security UserBearer
// @Produce json
// @Success 200 {object} catalog.Response{data=ShopSubscription}
// @Router /api/v1/shop/subscription [delete]
func unsubscribe(c *gin.Context, db *gorm.DB) (any, error) {
	return setSubscription(c, db, false)
}

func setSubscription(c *gin.Context, db *gorm.DB, value bool) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	var sub ShopSubscription
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ShopSubscription{UserID: uid}).Error; err != nil {
			return err
		}
		if err := tx.Clauses(lock).Where("user_id = ?", uid).Take(&sub).Error; err != nil {
			return err
		}
		before := strconv.FormatBool(sub.Subscribed)
		if sub.Subscribed != value {
			if err := tx.Model(&sub).Update("subscribed", value).Error; err != nil {
				return err
			}
		}
		return userAudit(c, tx, "shop_subscription", sub.ID, "subscription.set", before, strconv.FormatBool(value))
	})
	return sub, err
}

type SubscriptionState struct {
	Subscribed bool              `json:"subscribed"`
	Templates  []MessageTemplate `json:"templates"`
}

// @Summary C53 订阅状态及可申请的模板
// @Tags 订阅通知
// @Security UserBearer
// @Produce json
// @Success 200 {object} catalog.Response{data=SubscriptionState}
// @Router /api/v1/shop/subscription [get]
func subscription(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	var sub ShopSubscription
	if err := db.Where("user_id = ?", uid).Limit(1).Find(&sub).Error; err != nil {
		return nil, err
	}
	out := SubscriptionState{Subscribed: sub.Subscribed}
	err := db.Where("enabled = ?", true).Order("id").Find(&out.Templates).Error
	return out, err
}

type GrantRequest struct {
	TemplateCode string `json:"template_code"`
	TemplateID   string `json:"template_id"`
	GrantEvent   string `json:"grant_event"`
	Result       string `json:"result" enums:"accept,reject,ban,filter"`
}

// @Summary C55 记录一次微信订阅授权结果
// @Tags 订阅通知
// @Security UserBearer
// @Accept json
// @Produce json
// @Param body body GrantRequest true "授权事件"
// @Success 200 {object} catalog.Response{data=MessageGrant}
// @Failure 400,404,409 {object} catalog.Response
// @Router /api/v1/message-subscriptions [post]
func grant(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	var in GrantRequest
	if !request.Decode(c, &in) || !codePattern.MatchString(in.TemplateCode) || !templatePattern.MatchString(in.TemplateID) ||
		!eventPattern.MatchString(in.GrantEvent) {
		return nil, catalog.ErrInvalid
	}
	switch in.Result {
	case "accept", "reject", "ban", "filter":
	default:
		return nil, catalog.ErrInvalid
	}
	var row MessageGrant
	err := db.Transaction(func(tx *gorm.DB) error {
		var tmpl MessageTemplate
		if err := tx.Clauses(lock).Where("code = ?", in.TemplateCode).Take(&tmpl).Error; err != nil {
			return err
		}
		if err := tx.Clauses(lock).Where("user_id = ? AND template_code = ? AND grant_event = ?", uid, tmpl.Code, in.GrantEvent).
			Limit(1).Find(&row).Error; err != nil {
			return err
		}
		if row.ID != 0 {
			if row.Result != in.Result || row.TemplateID != in.TemplateID {
				return catalog.ErrConflict
			}
			row.Available = row.Available && row.ReservedBy == 0
			return nil
		}
		if !tmpl.Enabled || tmpl.TemplateID != in.TemplateID {
			return catalog.ErrConflict
		}
		row = MessageGrant{UserID: uid, TemplateCode: tmpl.Code, TemplateID: tmpl.TemplateID,
			GrantEvent: foundation.Key(in.GrantEvent), Result: in.Result, Available: in.Result == "accept"}
		if !row.Available {
			if err := tx.Model(&MessageGrant{}).Where("user_id = ? AND template_code = ? AND available = ?", uid, tmpl.Code, true).
				Update("available", false).Error; err != nil {
				return err
			}
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		return userAudit(c, tx, "message_grant", row.ID, "grant.record", "", row.TemplateCode+":"+row.Result)
	})
	return row, err
}

// @Summary A70 模板列表
// @Tags 消息管理
// @Security AdminBearer
// @Produce json
// @Param page query integer false "页码"
// @Param page_size query integer false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]MessageTemplate}}
// @Router /admin/v1/message-templates [get]
func templates(c *gin.Context, db *gorm.DB) (any, error) {
	if c.GetUint64("admin_id") == 0 {
		return nil, endpoint.ErrForbidden
	}
	return catalog.Paginate(c, db.Model(&MessageTemplate{}), &[]MessageTemplate{})
}

type TemplateRequest struct {
	Code       string            `json:"code"`
	TemplateID string            `json:"template_id"`
	EventType  string            `json:"event_type" enums:"group_open,payment,group_success,cutoff,arrival,coupon_expiry,activity"`
	FieldMap   map[string]string `json:"field_map,omitempty"`
	Enabled    *bool             `json:"enabled"`
}

// @Summary A71 登记微信模板
// @Tags 消息管理
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body TemplateRequest true "模板映射"
// @Success 200 {object} catalog.Response{data=MessageTemplate}
// @Failure 400,409 {object} catalog.Response
// @Router /admin/v1/message-templates [post]
func createTemplate(c *gin.Context, db *gorm.DB) (any, error) {
	return saveTemplate(c, db, 0)
}

// @Summary A72 修改模板 ID 和启停状态
// @Tags 消息管理
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path integer true "模板主键"
// @Param body body TemplateRequest true "模板映射，编码和用途不可变"
// @Success 200 {object} catalog.Response{data=MessageTemplate}
// @Failure 400,404,409 {object} catalog.Response
// @Router /admin/v1/message-templates/{id} [put]
func updateTemplate(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return saveTemplate(c, db, id)
}

func saveTemplate(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	if c.GetUint64("admin_id") == 0 {
		return nil, endpoint.ErrForbidden
	}
	var in TemplateRequest
	if !request.Decode(c, &in) || !codePattern.MatchString(in.Code) || !templatePattern.MatchString(in.TemplateID) ||
		!validType(in.EventType) || in.Enabled == nil || len(in.FieldMap) > 20 {
		return nil, catalog.ErrInvalid
	}
	seen := make(map[string]bool, len(in.FieldMap))
	for from, to := range in.FieldMap {
		if !fieldPattern.MatchString(from) || !fieldPattern.MatchString(to) || seen[to] {
			return nil, catalog.ErrInvalid
		}
		seen[to] = true
	}
	var row MessageTemplate
	err := db.Transaction(func(tx *gorm.DB) error {
		var before string
		if id == 0 {
			row = MessageTemplate{Code: in.Code, TemplateID: in.TemplateID, EventType: in.EventType, FieldMap: in.FieldMap, Enabled: *in.Enabled}
			if err := tx.Create(&row).Error; err != nil {
				return templateError(tx, id, in, err)
			}
		} else {
			if err := tx.Clauses(lock).Take(&row, id).Error; err != nil {
				return err
			}
			if row.Code != in.Code || row.EventType != in.EventType {
				return catalog.ErrConflict
			}
			before = summary(row)
			if row.TemplateID != in.TemplateID {
				if err := tx.Model(&MessageGrant{}).Where("template_code = ? AND available = ?", row.Code, true).
					Update("available", false).Error; err != nil {
					return err
				}
			}
			row.TemplateID, row.Enabled, row.FieldMap = in.TemplateID, *in.Enabled, in.FieldMap
			if err := tx.Save(&row).Error; err != nil {
				return templateError(tx, id, in, err)
			}
		}
		return catalog.Audit(c, tx, "message_template", row.ID, "template.save", before, summary(row))
	})
	return row, err
}

// TranslateError is off in the shared store. Check for the competing row
// rather than matching a driver-specific duplicate-key error string.
func templateError(tx *gorm.DB, id uint64, in TemplateRequest, err error) error {
	var existing MessageTemplate
	if tx.Clauses(lock).Where("id <> ? AND (code = ? OR template_id = ?)", id, in.Code, in.TemplateID).
		Take(&existing).Error == nil {
		return catalog.ErrConflict
	}
	return err
}

func summary(t MessageTemplate) string {
	return fmt.Sprintf("%s:%s template=%s enabled=%t fields=%v", t.EventType, t.Code, t.TemplateID, t.Enabled, t.FieldMap)
}

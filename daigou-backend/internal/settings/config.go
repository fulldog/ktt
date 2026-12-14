package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

const (
	rulesKey   foundation.Key = "rules"
	serviceKey foundation.Key = "customer_service"
)

var beijing = time.FixedZone("CST", 8*60*60)

func effectiveAt(row foundation.SystemConfig) *time.Time {
	if row.ID == 0 {
		return nil
	}
	at := row.EffectiveAt.In(beijing)
	return &at
}

// Rules is one immutable snapshot. The channel reference names a server-owned
// configuration, never credentials, a merchant ID, or a live payment client.
type Rules struct {
	Version               uint64 `json:"version"`
	OrdersEnabled         bool   `json:"orders_enabled"`
	PaymentsEnabled       bool   `json:"payments_enabled"`
	MarketingEnabled      bool   `json:"marketing_enabled"`
	PaymentMinutes        int    `json:"payment_minutes"`
	PaymentChannelRef     string `json:"payment_channel_ref"`
	CutoffReminderMinutes int    `json:"cutoff_reminder_minutes"`
	PickupWindowMinutes   int    `json:"pickup_window_minutes"`
}

func (r Rules) valid() bool {
	return r.PaymentMinutes >= 1 && r.PaymentMinutes <= 1440 &&
		(r.PaymentChannelRef == "server_default" || r.PaymentChannelRef == "server_backup") &&
		r.CutoffReminderMinutes >= 0 && r.CutoffReminderMinutes <= 1440 &&
		r.PickupWindowMinutes >= 1 && r.PickupWindowMinutes <= 10080
}

type RuleView struct {
	Rules
	EffectiveAt *time.Time        `json:"effective_at,omitempty"`
	ApproverID  uint64            `json:"approver_id,omitempty"`
	Impact      map[string]string `json:"impact"`
}

func ruleView(r Rules, row foundation.SystemConfig) RuleView {
	return RuleView{Rules: r, EffectiveAt: effectiveAt(row), ApproverID: row.ApproverID, Impact: map[string]string{
		"orders_enabled":          "仅新试算和建单；不影响存量查询、回调、核销和受控退款",
		"payments_enabled":        "仅新发预支付；不影响查单、回调和退款",
		"marketing_enabled":       "仅新营销活动和新报价；历史优惠分摊保持不变",
		"payment_minutes":         "新订单的支付期限（1–1440 分钟），不延长团截止时间",
		"payment_channel_ref":     "新订单使用的服务端渠道引用；历史交易沿用原渠道",
		"cutoff_reminder_minutes": "新团默认提前提醒时间（0–1440 分钟，0 不提醒）",
		"pickup_window_minutes":   "新团默认自提窗口（1–10080 分钟）",
	}}
}

// Version zero is the fixed, never-persisted initial snapshot of each stream.
func configRow(db *gorm.DB, key foundation.Key, version *uint64) (foundation.SystemConfig, error) {
	var row foundation.SystemConfig
	if version != nil && *version == 0 {
		return row, nil
	}
	q := db.Where("config_key = ?", key)
	if version != nil {
		q = q.Where("version = ?", *version)
	}
	err := q.Order("version DESC").Take(&row).Error
	if version == nil && errors.Is(err, gorm.ErrRecordNotFound) {
		return row, nil
	}
	return row, err
}

func readRules(db *gorm.DB, version *uint64) (Rules, foundation.SystemConfig, error) {
	row, err := configRow(db, rulesKey, version)
	if err != nil {
		return Rules{}, row, err
	}
	if row.ID == 0 {
		return Rules{
			OrdersEnabled: true, PaymentsEnabled: true, PaymentMinutes: 15,
			PaymentChannelRef: "server_default", CutoffReminderMinutes: 30, PickupWindowMinutes: 1440,
		}, row, nil
	}
	var rules Rules
	if err := json.Unmarshal([]byte(row.Parameters), &rules); err != nil || !rules.valid() ||
		rules.Version == 0 || rules.Version != row.Version {
		return Rules{}, row, errors.New("invalid persisted rules snapshot")
	}
	return rules, row, nil
}

// Current reads through the supplied order transaction. On MySQL, use a
// current read even when a previous query established a repeatable-read snapshot.
func Current(db *gorm.DB) (Rules, error) {
	r, _, err := readRules(db.Clauses(clause.Locking{Strength: "SHARE"}), nil)
	return r, err
}

func queryVersion(c *gin.Context) (*uint64, error) {
	raw, ok := c.GetQuery("version")
	if !ok {
		return nil, nil
	}
	v, err := strconv.ParseUint(raw, 10, 63)
	if err != nil {
		return nil, catalog.ErrInvalid
	}
	return &v, nil
}

// @Summary A88 查询系统参数、版本、审批人与影响范围
// @Tags 后台系统参数
// @Security AdminBearer
// @Produce json
// @Param version query int false "留空查当前，0 查初始版本"
// @Success 200 {object} catalog.Response{data=RuleView}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/system-configs [get]
func getRules(c *gin.Context, db *gorm.DB) (any, error) {
	v, err := queryVersion(c)
	if err != nil {
		return nil, err
	}
	r, row, err := readRules(db, v)
	return ruleView(r, row), err
}

type RuleChange struct {
	Version *uint64 `json:"version" binding:"required" example:"0"`
	// 开关为布尔值，分钟为整数，渠道为 server_default 或 server_backup。
	Value any `json:"value" binding:"required"`
}

func (r *Rules) change(key string, value any) error {
	switch key {
	case "orders_enabled", "payments_enabled", "marketing_enabled":
		b, ok := value.(bool)
		if !ok {
			return catalog.ErrInvalid
		}
		switch key {
		case "orders_enabled":
			r.OrdersEnabled = b
		case "payments_enabled":
			r.PaymentsEnabled = b
		case "marketing_enabled":
			r.MarketingEnabled = b
		}
	case "payment_minutes", "cutoff_reminder_minutes", "pickup_window_minutes":
		n, ok := value.(float64)
		if !ok || n < 0 || n > 10080 || float64(int(n)) != n {
			return catalog.ErrInvalid
		}
		switch key {
		case "payment_minutes":
			r.PaymentMinutes = int(n)
		case "cutoff_reminder_minutes":
			r.CutoffReminderMinutes = int(n)
		case "pickup_window_minutes":
			r.PickupWindowMinutes = int(n)
		}
	case "payment_channel_ref":
		s, ok := value.(string)
		if !ok {
			return catalog.ErrInvalid
		}
		r.PaymentChannelRef = s
	default:
		return catalog.ErrInvalid
	}
	if !r.valid() {
		return catalog.ErrInvalid
	}
	return nil
}

// @Summary A89 发布单个白名单参数（立即生效，追加完整规则快照）
// @Tags 后台系统参数
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param key path string true "参数名" Enums(orders_enabled,payments_enabled,marketing_enabled,payment_minutes,payment_channel_ref,cutoff_reminder_minutes,pickup_window_minutes)
// @Param body body RuleChange true "A88 读取的当前 version 与单个新值 value"
// @Success 200 {object} catalog.Response{data=RuleView}
// @Failure 400,401,403,409,500 {object} catalog.Response
// @Router /admin/v1/system-configs/{key} [put]
func publishRules(c *gin.Context, db *gorm.DB) (any, error) {
	var req RuleChange
	if !request.Decode(c, &req) || req.Version == nil || req.Value == nil {
		return nil, catalog.ErrInvalid
	}
	key := c.Param("key")
	var result RuleView
	err := db.Transaction(func(tx *gorm.DB) error {
		r, _, err := readRules(tx, nil)
		if err != nil {
			return err
		}
		if err := r.change(key, req.Value); err != nil {
			return err
		}
		if *req.Version != r.Version {
			return catalog.ErrConflict
		}
		r.Version++
		row, err := appendConfig(c, tx, rulesKey, r.Version, r, "", "rules."+key)
		result = ruleView(r, row)
		return err
	})
	return result, err
}

// The unique (config_key, version) constraint arbitrates concurrent publishers,
// including the very first publication when there is no existing row to lock.
func appendConfig(c *gin.Context, tx *gorm.DB, key foundation.Key, version uint64, params any, entry, action string) (foundation.SystemConfig, error) {
	var row foundation.SystemConfig
	data, err := json.Marshal(params)
	if err != nil {
		return row, err
	}
	row = foundation.SystemConfig{
		ConfigKey: key, Version: version, Parameters: string(data), ServiceEntry: entry,
		EffectiveAt: tx.NowFunc().UTC().Truncate(time.Millisecond), ApproverID: c.GetUint64("admin_id"),
	}
	if err := tx.Create(&row).Error; err != nil {
		var my *mysql.MySQLError
		var sqlite interface{ Code() int }
		if errors.Is(err, gorm.ErrDuplicatedKey) || (errors.As(err, &my) && my.Number == 1062) ||
			(errors.As(err, &sqlite) && sqlite.Code() == 2067) {
			return row, catalog.ErrConflict
		}
		return row, err
	}
	before := fmt.Sprintf("key=%s version=%d", key, version-1)
	after := fmt.Sprintf("key=%s version=%d", key, version)
	return row, catalog.Audit(c, tx, "system_config", row.ID, action, before, after)
}

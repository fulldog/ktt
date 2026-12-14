package notify

import (
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/pkg/wechat"
)

// Read only the shared V3 columns; business modules call Enqueue, so importing
// them here would introduce a cycle.
func participants(tx *gorm.DB, groupID uint64) *gorm.DB {
	return tx.Table("t_order").Where("group_id = ? AND status IN ?", groupID, []string{"paid", "ready"})
}

func businessCheck(tx *gorm.DB, t task, now time.Time) (string, error) {
	var q *gorm.DB
	switch t.Type {
	case Activity:
		// A campaign is scoped by the operator's event number and time window.
		return "", nil
	case GroupOpen, GroupSuccess, Cutoff:
		var group struct {
			ID          uint64
			Status      string
			Decision    string
			MinQuantity int64
			CutoffAt    time.Time
		}
		if err := tx.Table("t_group").Where("id = ?", t.BusinessID).Limit(1).Find(&group).Error; err != nil {
			return "", err
		}
		if group.ID == 0 {
			return "group_missing", nil
		}
		if t.Type == GroupSuccess {
			if group.MinQuantity <= 0 || group.Decision != "success" || (group.Status != "closed" && group.Status != "ready") {
				return "not_formed", nil
			}
		} else {
			if group.Status != "open" || !now.Before(group.CutoffAt) {
				return "group_closed", nil
			}
			if t.Type == GroupOpen {
				return "", nil
			}
			if group.CutoffAt.UnixMilli() != t.ExpiresAt.UnixMilli() {
				return "cutoff_changed", nil
			}
		}
		q = participants(tx, t.BusinessID).Where("user_id = ?", t.UserID)
	case Payment, Arrival:
		q = tx.Table("t_order").Where("id = ? AND user_id = ?", t.BusinessID, t.UserID)
		if t.Type == Payment {
			q = q.Where("status IN ?", []string{"paid", "ready", "completed"})
		} else {
			// Only the first whole-order ready transition may enqueue Arrival.
			q = q.Where("status = ? AND refund_status IN ?", "ready", []string{"", "none", "partial"})
		}
	case CouponExpiry:
		q = tx.Table("t_user_coupon").Where("id = ? AND user_id = ? AND status = ? AND expires_at > ?",
			t.BusinessID, t.UserID, "available", now)
	default:
		return "invalid_event", nil
	}
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return "", err
	}
	if n == 0 {
		return "ineligible", nil
	}
	return "", nil
}

func check(tx *gorm.DB, t task, push *wechat.Push) (string, error) {
	now := tx.NowFunc()
	if !now.Before(t.ExpiresAt) {
		return "expired", nil
	}
	if t.TemplateID == "" {
		return "no_template", nil
	}
	var tmpl MessageTemplate
	if err := tx.Clauses(lock).Where("code = ?", t.TemplateCode).Limit(1).Find(&tmpl).Error; err != nil {
		return "", err
	}
	if !tmpl.Enabled || tmpl.EventType != t.Type || tmpl.TemplateID != t.TemplateID {
		return "template_changed", nil
	}
	if t.SubscribersOnly {
		var sub ShopSubscription
		if err := tx.Where("user_id = ?", t.UserID).Limit(1).Find(&sub).Error; err != nil {
			return "", err
		}
		if !sub.Subscribed {
			return "unsubscribed", nil
		}
	}
	var user struct {
		OpenID string `gorm:"column:openid"`
	}
	if err := tx.Table("t_user").Select("openid").Where("id = ?", t.UserID).Limit(1).Find(&user).Error; err != nil {
		return "", err
	}
	if strings.TrimSpace(user.OpenID) == "" {
		return "no_recipient", nil
	}
	if reason, err := businessCheck(tx, t, now); reason != "" || err != nil {
		return reason, err
	}
	data := t.Data
	if len(tmpl.FieldMap) > 0 {
		data = make(map[string]string, len(tmpl.FieldMap))
		for from, to := range tmpl.FieldMap {
			value, ok := t.Data[from]
			if !ok {
				return "missing_field", nil
			}
			data[to] = value
		}
	}
	*push = wechat.Push{OpenID: user.OpenID, TemplateID: tmpl.TemplateID, Page: t.Page, Data: data}
	return "", nil
}

// C55 and template edits lock the same template first. A reservation survives
// retries, but a later rejection or template edit revokes it immediately.
func availableGrant(tx *gorm.DB, rec PushRecord) (uint64, error) {
	q := tx.Clauses(lock).Where("user_id = ? AND template_code = ? AND result = ? AND available = ?",
		rec.UserID, rec.TemplateCode, "accept", true)
	if rec.GrantID == 0 {
		q = q.Where("reserved_by = 0")
	} else {
		q = q.Where("id = ? AND reserved_by = ?", rec.GrantID, rec.ID)
	}
	var g MessageGrant
	if err := q.Order("id").Limit(1).Find(&g).Error; err != nil {
		return 0, err
	}
	if g.TemplateID != rec.TemplateID {
		return 0, nil
	}
	return g.ID, nil
}

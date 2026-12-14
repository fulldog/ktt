package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type BroadcastRequest struct {
	EventType    string            `json:"event_type" enums:"activity,group_open"`
	BusinessID   uint64            `json:"business_id"`
	TemplateCode string            `json:"template_code"`
	Audience     string            `json:"audience" enums:"all,users,labels,subscribers"`
	UserIDs      []uint64          `json:"user_ids,omitempty"`
	LabelIDs     []uint64          `json:"label_ids,omitempty"`
	Page         string            `json:"page,omitempty"`
	Data         map[string]string `json:"data"`
	NotBefore    time.Time         `json:"not_before,omitempty"`
	ExpiresAt    time.Time         `json:"expires_at"`
}

type Batch struct {
	BatchNo    string `json:"batch_no"`
	Recipients int    `json:"recipients"`
}

func (in BroadcastRequest) recipients(tx *gorm.DB) ([]uint64, error) {
	const maxBatch = 500
	q := tx.Table("t_user")
	switch in.Audience {
	case "all":
	case "users":
		q = q.Where("id IN ?", in.UserIDs)
	case "labels":
		q = q.Where("id IN (?)", tx.Table("t_user_label_rel").Select("user_id").Where("label_id IN ?", in.LabelIDs))
	case "subscribers":
		q = q.Where("id IN (?)", tx.Model(&ShopSubscription{}).Select("user_id").Where("subscribed = ?", true))
	default:
		return nil, catalog.ErrInvalid
	}
	if (in.Audience == "users") != (len(in.UserIDs) > 0) || (in.Audience == "labels") != (len(in.LabelIDs) > 0) ||
		len(in.UserIDs) > maxBatch || len(in.LabelIDs) > 100 {
		return nil, catalog.ErrInvalid
	}
	for _, ids := range [][]uint64{in.UserIDs, in.LabelIDs} {
		for _, id := range ids {
			if !validID(id) {
				return nil, catalog.ErrInvalid
			}
		}
	}
	var ids []uint64
	if err := q.Order("id").Limit(maxBatch+1).Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	if len(ids) > maxBatch {
		return nil, catalog.ErrInvalid
	}
	if len(ids) == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	return ids, nil
}

// @Summary A73 圈选受众并发起活动或开团推送
// @Tags 消息管理
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param Idempotency-Key header string true "同一批次重试保持不变"
// @Param body body BroadcastRequest true "单批最多 500 人"
// @Success 200 {object} catalog.Response{data=Batch}
// @Failure 400,404,409 {object} catalog.Response
// @Router /admin/v1/message-pushes [post]
func broadcast(c *gin.Context, db *gorm.DB) (any, error) {
	actor := c.GetUint64("admin_id")
	if actor == 0 {
		return nil, endpoint.ErrForbidden
	}
	var in BroadcastRequest
	key := c.GetHeader("Idempotency-Key")
	if !request.Decode(c, &in) || !eventPattern.MatchString(key) || (in.EventType != Activity && in.EventType != GroupOpen) {
		return nil, catalog.ErrInvalid
	}
	event := Event{Type: in.EventType, BusinessID: in.BusinessID, TemplateCode: in.TemplateCode,
		Data: in.Data, Page: in.Page, NotBefore: in.NotBefore, ExpiresAt: in.ExpiresAt}
	if err := event.validate(); err != nil {
		return nil, err
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, catalog.ErrInvalid
	}
	out := Batch{BatchNo: fmt.Sprintf("admin:%d:%s", actor, key)}
	ref, err := foundation.Do(c.Request.Context(), db, foundation.Request{
		ActorType: "admin", ActorID: actor, Operation: "A73", RequestKey: key, Payload: body,
	}, func(tx *gorm.DB) (string, error) {
		if !tx.NowFunc().Before(event.ExpiresAt) {
			return "", catalog.ErrInvalid
		}
		ids, err := in.recipients(tx)
		if err != nil {
			return "", err
		}
		t, err := snapshot(tx, event, out.BatchNo)
		if err != nil {
			return "", err
		}
		t.SubscribersOnly = t.SubscribersOnly || in.Audience == "subscribers"
		for _, uid := range ids {
			t.UserID = uid
			if err := enqueue(tx, t, true); err != nil {
				return "", err
			}
		}
		after := fmt.Sprintf("%s %s:%s audience=%s recipients=%d", out.BatchNo, event.Type, event.TemplateCode, in.Audience, len(ids))
		return strconv.Itoa(len(ids)), catalog.Audit(c, tx, "message_push", event.BusinessID, "push.create", "", after)
	})
	if errors.Is(err, foundation.ErrConflict) {
		return nil, catalog.ErrConflict
	}
	if err != nil {
		return nil, err
	}
	out.Recipients, err = strconv.Atoi(ref)
	return out, err
}

// @Summary A74 推送明细（受理并非已读）
// @Tags 消息管理
// @Security AdminBearer
// @Produce json
// @Param batch_no query string false "批次"
// @Param status query string false "明细状态" Enums(processing,accepted,failed,skipped)
// @Param user_id query integer false "用户"
// @Param event_type query string false "用途"
// @Param template_code query string false "模板编码"
// @Param page query integer false "页码"
// @Param page_size query integer false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]PushRecord}}
// @Router /admin/v1/message-pushes [get]
func records(c *gin.Context, db *gorm.DB) (any, error) {
	if c.GetUint64("admin_id") == 0 {
		return nil, endpoint.ErrForbidden
	}
	q := db.Model(&PushRecord{})
	if s := c.Query("batch_no"); s != "" {
		q = q.Where("batch_no = ?", s)
	}
	if s := c.Query("status"); s != "" {
		switch s {
		case Processing, Accepted, Failed, Skipped:
			q = q.Where("status = ?", s)
		default:
			return nil, catalog.ErrInvalid
		}
	}
	if s := c.Query("event_type"); s != "" {
		if !validType(s) {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("event_type = ?", s)
	}
	if s := c.Query("template_code"); s != "" {
		if !codePattern.MatchString(s) {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("template_code = ?", s)
	}
	if s := c.Query("user_id"); s != "" {
		id, err := strconv.ParseUint(s, 10, 63)
		if err != nil || id == 0 {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("user_id = ?", id)
	}
	return catalog.Paginate(c, q.Order("id DESC"), &[]PushRecord{})
}

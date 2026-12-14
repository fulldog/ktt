package settings

import (
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

const (
	pending = "pending"
	handled = "handled"
)

type Feedback struct {
	ID        uint64     `gorm:"primaryKey" json:"id"`
	UserID    uint64     `gorm:"not null;index" json:"user_id"`
	Content   string     `gorm:"type:text;not null" json:"content"`
	Status    string     `gorm:"size:16;not null;index:idx_feedback_queue" json:"status" enums:"pending,handled"`
	Result    string     `gorm:"type:text;not null" json:"result"`
	HandlerID uint64     `gorm:"not null" json:"handler_id"`
	HandledAt *time.Time `json:"handled_at"`
	CreatedAt time.Time  `gorm:"not null;index:idx_feedback_queue" json:"created_at"`
	UpdatedAt time.Time  `gorm:"not null" json:"updated_at"`
}

func (Feedback) TableName() string { return "t_feedback" }

func (f *Feedback) displayTimes() {
	f.CreatedAt = f.CreatedAt.In(beijing)
	f.UpdatedAt = f.UpdatedAt.In(beijing)
	if f.HandledAt != nil {
		at := f.HandledAt.In(beijing)
		f.HandledAt = &at
	}
}

type FeedbackRequest struct {
	Content string `json:"content" binding:"required" maxLength:"2000"`
}

type FeedbackResult struct {
	Result string `json:"result" binding:"required" maxLength:"2000"`
}

type FeedbackReceipt struct {
	ID     uint64 `json:"id"`
	Status string `json:"status"`
}

// @Summary C59 登录用户提交反馈
// @Tags 小程序客服
// @Security UserBearer
// @Accept json
// @Produce json
// @Param body body FeedbackRequest true "反馈内容"
// @Success 200 {object} catalog.Response{data=FeedbackReceipt}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /api/v1/feedbacks [post]
func submitFeedback(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	var req FeedbackRequest
	if !request.Decode(c, &req) {
		return nil, catalog.ErrInvalid
	}
	f := Feedback{UserID: uid, Content: strings.TrimSpace(req.Content), Status: pending}
	if !validText(f.Content, 2000) {
		return nil, catalog.ErrInvalid
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&f).Error; err != nil {
			return err
		}
		return tx.Create(&foundation.AuditLog{
			ActorType: "user", ActorID: uid, ObjectType: "feedback", ObjectID: f.ID,
			Action: "feedback.submit", AfterSummary: pending, TraceID: c.Writer.Header().Get(response.TraceHeader),
		}).Error
	})
	return FeedbackReceipt{ID: f.ID, Status: f.Status}, err
}

// @Summary A111 查询用户反馈与处理记录
// @Tags 后台客服
// @Security AdminBearer
// @Produce json
// @Param status query string false "处理状态" Enums(pending,handled)
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Feedback}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/feedbacks [get]
func listFeedback(c *gin.Context, db *gorm.DB) (any, error) {
	q := db.Model(&Feedback{})
	if s, ok := c.GetQuery("status"); ok {
		if s != pending && s != handled {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("status = ?", s)
	}
	var rows []Feedback
	page, err := catalog.Paginate(c, q.Order("created_at DESC"), &rows)
	for i := range rows {
		rows[i].displayTimes()
	}
	return page, err
}

// @Summary A112 记录反馈处理结果（仅限待处理）
// @Tags 后台客服
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "反馈 ID"
// @Param body body FeedbackResult true "处理结果"
// @Success 200 {object} catalog.Response{data=Feedback}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/feedbacks/{id} [patch]
func handleFeedback(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req FeedbackResult
	if !request.Decode(c, &req) {
		return nil, catalog.ErrInvalid
	}
	req.Result = strings.TrimSpace(req.Result)
	if !validText(req.Result, 2000) {
		return nil, catalog.ErrInvalid
	}
	var f Feedback
	err = db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&Feedback{}).Where("id = ? AND status = ?", id, pending).Updates(map[string]any{
			"status": handled, "result": req.Result, "handler_id": c.GetUint64("admin_id"), "handled_at": tx.NowFunc().UTC(),
		})
		if res.Error != nil {
			return res.Error
		}
		if err := tx.Take(&f, id).Error; err != nil {
			return err
		}
		if res.RowsAffected != 1 {
			return catalog.ErrConflict
		}
		return catalog.Audit(c, tx, "feedback", id, "feedback.handle", pending, handled)
	})
	f.displayTimes()
	return f, err
}

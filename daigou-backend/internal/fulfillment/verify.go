package fulfillment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
)

func codeDigest(code string) foundation.Key {
	sum := sha256.Sum256([]byte(code))
	return foundation.Key(hex.EncodeToString(sum[:]))
}

func newPickupToken() (string, foundation.Key) {
	code := strings.ToUpper(randomHex(8))
	return code, codeDigest(code)
}

type PickupCodeView struct {
	OrderID       uint64    `json:"order_id"`
	OrderNo       string    `json:"order_no"`
	GroupID       uint64    `json:"group_id"`
	PickupPointID uint64    `json:"pickup_point_id"`
	Code          string    `json:"code"`
	Status        string    `json:"status"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// @Summary C35 获取有效提货码
// @Tags 小程序履约
// @Security UserBearer
// @Param id path int true "订单 ID"
// @Param refresh query bool false "是否刷新替换原提货码"
// @Success 200 {object} catalog.Response{data=PickupCodeView}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/orders/{id}/pickup-code [get]
func userPickupCode(c *gin.Context, db *gorm.DB) (any, error) {
	orderID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	uid := c.GetUint64("user_id")
	refresh := c.Query("refresh") == "true"

	var out PickupCodeView
	err = db.Transaction(func(tx *gorm.DB) error {
		g, o, items, err := trade.LockOrder(tx, orderID)
		if err != nil {
			return err
		}
		if o.UserID != uid {
			return gorm.ErrRecordNotFound
		}
		eligible, _, _ := orderEligibleForPickup(g, o, items)
		if !eligible || o.Status != trade.Ready {
			if o.Status == trade.Cancelled {
				_ = tx.Model(&PickupCode{}).Where("order_id = ? AND status IN ?", o.ID, []string{CodeActive, CodePaused}).
					Update("status", CodeVoid).Error
			} else if !trade.RefundClear(o) {
				_ = tx.Model(&PickupCode{}).Where("order_id = ? AND status = ?", o.ID, CodeActive).
					Update("status", CodePaused).Error
			}
			return catalog.ErrConflict
		}

		now := tx.NowFunc().UTC()
		expiresAt := g.PickupEnd.UTC()
		if !now.Before(expiresAt) {
			expiresAt = now.Add(24 * time.Hour)
		}

		var pc PickupCode
		res := tx.Clauses(writeLock).Where("order_id = ?", o.ID).Limit(1).Find(&pc)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			code, digest := newPickupToken()
			pc = PickupCode{
				OrderID:       o.ID,
				GroupID:       g.ID,
				PickupPointID: o.PickupPointID,
				UserID:        o.UserID,
				Code:          code,
				CodeDigest:    digest,
				Status:        CodeActive,
				ExpiresAt:     expiresAt,
			}
			if err := tx.Create(&pc).Error; err != nil {
				return err
			}
		} else if refresh || pc.Status != CodeActive || !now.Before(pc.ExpiresAt) {
			code, digest := newPickupToken()
			if err := one(tx.Model(&pc).Updates(map[string]any{
				"code":        code,
				"code_digest": digest,
				"status":      CodeActive,
				"expires_at":  expiresAt,
			})); err != nil {
				return err
			}
			pc.Code = code
			pc.CodeDigest = digest
			pc.Status = CodeActive
			pc.ExpiresAt = expiresAt
		}
		pc = pc.present()
		out = PickupCodeView{
			OrderID:       o.ID,
			OrderNo:       o.OrderNo,
			GroupID:       g.ID,
			PickupPointID: o.PickupPointID,
			Code:          pc.Code,
			Status:        pc.Status,
			ExpiresAt:     pc.ExpiresAt,
		}
		return nil
	})
	return out, err
}

type PreviewRequest struct {
	Code    string `json:"code"`
	OrderID uint64 `json:"order_id"`
	OrderNo string `json:"order_no"`
}

type PreviewItem struct {
	OrderItemID  uint64 `json:"order_item_id"`
	SKUID        uint64 `json:"sku_id"`
	ProductName  string `json:"product_name"`
	Spec         string `json:"spec"`
	Quantity     int64  `json:"quantity"`
	RefundedQty  int64  `json:"refunded_qty"`
	RefundingQty int64  `json:"refunding_qty"`
	AllocatedQty int64  `json:"allocated_qty"`
	DeliveredQty int64  `json:"delivered_qty"`
	DueQty       int64  `json:"due_qty"`
}

type PreviewResponse struct {
	Eligible      bool          `json:"eligible"`
	BlockReasons  []string      `json:"block_reasons"`
	OrderID       uint64        `json:"order_id"`
	OrderNo       string        `json:"order_no"`
	GroupID       uint64        `json:"group_id"`
	PickupPointID uint64        `json:"pickup_point_id"`
	UserID        uint64        `json:"user_id"`
	OrderStatus   string        `json:"order_status"`
	RefundStatus  string        `json:"refund_status"`
	TotalDueQty   int64         `json:"total_due_qty"`
	Items         []PreviewItem `json:"items"`
}

// @Summary A126 按码或订单号预览核销资格、件数和阻断原因（不改变状态）
// @Tags 后台履约
// @Security AdminBearer
// @Accept json
// @Param body body PreviewRequest true "提货码或订单标识"
// @Success 200 {object} catalog.Response{data=PreviewResponse}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/verifications/preview [post]
func adminPreviewVerification(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	var in PreviewRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in.Code = strings.TrimSpace(in.Code)
	in.OrderNo = strings.TrimSpace(in.OrderNo)
	if in.Code == "" && in.OrderID == 0 && in.OrderNo == "" {
		return nil, catalog.ErrInvalid
	}

	var pc PickupCode
	var hasCode bool
	var o trade.Order
	if in.Code != "" {
		if err := db.Where("code_digest = ?", codeDigest(in.Code)).Take(&pc).Error; err != nil {
			return nil, err
		}
		hasCode = true
		if err := db.Take(&o, pc.OrderID).Error; err != nil {
			return nil, err
		}
	} else if in.OrderID != 0 {
		if err := db.Take(&o, in.OrderID).Error; err != nil {
			return nil, err
		}
	} else {
		if err := db.Where("order_no = ?", in.OrderNo).Take(&o).Error; err != nil {
			return nil, err
		}
	}
	if err := sc.allowPoint(o.PickupPointID); err != nil {
		return nil, err
	}

	var g group.Group
	if err := db.Take(&g, o.GroupID).Error; err != nil {
		return nil, err
	}
	var items []trade.Item
	if err := db.Where("order_id = ?", o.ID).Order("sku_id").Find(&items).Error; err != nil {
		return nil, err
	}

	eligible, totalDue, reasons := orderEligibleForPickup(g, o, items)
	if o.Status != trade.Ready && !slices.Contains(reasons, "already_verified") && !slices.Contains(reasons, "order_not_ready") {
		reasons = append(reasons, "order_not_ready")
		eligible = false
	}
	if hasCode {
		if pc.Status != CodeActive {
			reasons = append(reasons, "code_"+pc.Status)
			eligible = false
		} else if !db.NowFunc().Before(pc.ExpiresAt) {
			reasons = append(reasons, "code_expired")
			eligible = false
		}
	}
	if reasons == nil {
		reasons = []string{}
	}

	pItems := make([]PreviewItem, 0, len(items))
	for _, it := range items {
		due := it.Quantity - it.RefundedQty - it.DeliveredQty
		if due < 0 {
			due = 0
		}
		pItems = append(pItems, PreviewItem{
			OrderItemID:  it.ID,
			SKUID:        it.SKUID,
			ProductName:  it.ProductName,
			Spec:         it.Spec,
			Quantity:     it.Quantity,
			RefundedQty:  it.RefundedQty,
			RefundingQty: it.RefundingQty,
			AllocatedQty: it.AllocatedQty,
			DeliveredQty: it.DeliveredQty,
			DueQty:       due,
		})
	}
	return PreviewResponse{
		Eligible:      eligible,
		BlockReasons:  reasons,
		OrderID:       o.ID,
		OrderNo:       o.OrderNo,
		GroupID:       o.GroupID,
		PickupPointID: o.PickupPointID,
		UserID:        o.UserID,
		OrderStatus:   o.Status,
		RefundStatus:  o.RefundStatus,
		TotalDueQty:   totalDue,
		Items:         pItems,
	}, nil
}

type ScanVerifyRequest struct {
	Code   string `json:"code"`
	Remark string `json:"remark"`
}

type DirectVerifyRequest struct {
	OrderID  uint64 `json:"order_id"`
	OrderNo  string `json:"order_no"`
	Evidence string `json:"evidence"`
	Reason   string `json:"reason"`
}

type handoverInput struct {
	Method   string
	Code     string
	OrderID  uint64
	OrderNo  string
	Evidence string
	Reason   string
}

var errHandoverBlocked = errors.New("handover blocked")

// executeHandover is the single shared transaction used by both A60 (scan) and
// A61 (direct). It locks in trade order (group -> order -> SKU), guarantees
// at-most-once handover per order via both conditional updates and
// u(success_order_id), is mutually exclusive with in-flight refunds, and calls
// marketing.Handover in the same transaction when marketing was enabled.
func executeHandover(c *gin.Context, db *gorm.DB, sc actorScope, op string, in handoverInput) (any, error) {
	key, err := idempotencyKey(c)
	if err != nil {
		return nil, err
	}

	var digest foundation.Key
	var resolvedOrderID uint64
	if in.Method == MethodScan {
		digest = codeDigest(in.Code)
		var pc PickupCode
		if err := db.Where("code_digest = ?", digest).Take(&pc).Error; err != nil {
			return nil, err
		}
		resolvedOrderID = pc.OrderID
	} else if in.OrderID != 0 {
		var o trade.Order
		if err := db.Select("id").Take(&o, in.OrderID).Error; err != nil {
			return nil, err
		}
		resolvedOrderID = o.ID
	} else {
		var o trade.Order
		if err := db.Select("id").Where("order_no = ?", in.OrderNo).Take(&o).Error; err != nil {
			return nil, err
		}
		resolvedOrderID = o.ID
	}

	var failedRecord *Verification
	run := func(tx *gorm.DB) (Verification, error) {
		g, o, items, err := trade.LockOrder(tx, resolvedOrderID)
		if err != nil {
			return Verification{}, err
		}
		if err := sc.allowPoint(o.PickupPointID); err != nil {
			return Verification{}, err
		}

		eligible, totalDue, reasons := orderEligibleForPickup(g, o, items)
		if o.Status != trade.Ready && !slices.Contains(reasons, "already_verified") && !slices.Contains(reasons, "order_not_ready") {
			reasons = append(reasons, "order_not_ready")
			eligible = false
		}
		var pc PickupCode
		pcRes := tx.Clauses(writeLock).Where("order_id = ?", o.ID).Limit(1).Find(&pc)
		if pcRes.Error != nil {
			return Verification{}, pcRes.Error
		}
		if in.Method == MethodScan {
			if pcRes.RowsAffected == 0 || pc.CodeDigest != digest {
				reasons = append(reasons, "code_invalid")
				eligible = false
			} else if pc.Status != CodeActive {
				reasons = append(reasons, "code_"+pc.Status)
				eligible = false
			} else if !tx.NowFunc().Before(pc.ExpiresAt) {
				reasons = append(reasons, "code_expired")
				eligible = false
			}
		}

		var existingSuccess int64
		if err := tx.Model(&Verification{}).Where("success_order_id = ?", o.ID).Count(&existingSuccess).Error; err != nil {
			return Verification{}, err
		}
		if existingSuccess > 0 && !slices.Contains(reasons, "already_verified") {
			reasons = append(reasons, "already_verified")
			eligible = false
		}

		now := tx.NowFunc().UTC()
		if !eligible {
			failedRecord = &Verification{
				OrderID:       o.ID,
				OrderNo:       o.OrderNo,
				GroupID:       g.ID,
				UserID:        o.UserID,
				PickupPointID: o.PickupPointID,
				Method:        in.Method,
				OperatorID:    sc.AdminID,
				Evidence:      in.Evidence,
				Reason:        in.Reason,
				Result:        VerifyFailed,
				FailReason:    strings.Join(reasons, ","),
				VerifiedAt:    now,
			}
			return Verification{}, errHandoverBlocked
		}

		if err := one(tx.Model(&trade.Order{}).
			Where("id = ? AND status = ? AND refunding_cents = 0", o.ID, trade.Ready).
			Updates(map[string]any{"status": trade.Completed, "completed_at": now})); err != nil {
			return Verification{}, err
		}
		for _, it := range items {
			due := it.Quantity - it.RefundedQty
			if due <= 0 {
				continue
			}
			if err := one(tx.Model(&trade.Item{}).
				Where("id = ? AND delivered_qty = 0 AND refunding_qty = 0 AND allocated_qty = ?", it.ID, due).
				Update("delivered_qty", due)); err != nil {
				return Verification{}, err
			}
		}
		if pcRes.RowsAffected > 0 {
			if err := tx.Model(&pc).Update("status", CodeUsed).Error; err != nil {
				return Verification{}, err
			}
		}

		oid := o.ID
		v := Verification{
			OrderID:        o.ID,
			OrderNo:        o.OrderNo,
			GroupID:        g.ID,
			UserID:         o.UserID,
			PickupPointID:  o.PickupPointID,
			Method:         in.Method,
			OperatorID:     sc.AdminID,
			Evidence:       in.Evidence,
			Reason:         in.Reason,
			Result:         VerifySuccess,
			SuccessOrderID: &oid,
			DeliveredQty:   totalDue,
			VerifiedAt:     now,
		}
		if err := tx.Create(&v).Error; err != nil {
			return Verification{}, err
		}

		if o.MarketingEnabled {
			if err := marketing.Handover(tx, o.ID); err != nil {
				return Verification{}, err
			}
		}

		var remaining int64
		if err := tx.Model(&trade.Order{}).
			Where("group_id = ? AND status NOT IN ?", g.ID, []string{trade.Completed, trade.Cancelled}).
			Count(&remaining).Error; err != nil {
			return Verification{}, err
		}
		if remaining == 0 && g.Status == "ready" {
			if err := one(tx.Model(&group.Group{}).Where("id = ? AND status = ?", g.ID, "ready").
				Updates(map[string]any{"status": "completed", "version": gorm.Expr("version + 1")})); err != nil {
				return Verification{}, err
			}
		}

		if err := catalog.Audit(c, tx, "order", o.ID, "verification."+in.Method,
			fmt.Sprintf("status=%s", o.Status),
			fmt.Sprintf("verification_id=%d delivered=%d method=%s", v.ID, totalDue, in.Method)); err != nil {
			return Verification{}, err
		}
		return v.present(), nil
	}

	var out Verification
	if key != "" {
		payload, _ := json.Marshal(in)
		ref, err := foundation.Do(c.Request.Context(), db, foundation.Request{
			ActorType:  "admin",
			ActorID:    sc.AdminID,
			Operation:  op,
			RequestKey: key,
			Payload:    payload,
		}, func(tx *gorm.DB) (string, error) {
			v, err := run(tx)
			if err != nil {
				return "", err
			}
			out = v
			return strconv.FormatUint(v.ID, 10), nil
		})
		if err != nil {
			if errors.Is(err, errHandoverBlocked) && failedRecord != nil {
				_ = db.Create(failedRecord).Error
				return nil, catalog.ErrConflict
			}
			return nil, err
		}
		if out.ID == 0 {
			vid, _ := strconv.ParseUint(ref, 10, 64)
			if err := db.Take(&out, vid).Error; err != nil {
				return nil, err
			}
			out = out.present()
		}
		return out, nil
	}

	err = db.Transaction(func(tx *gorm.DB) error {
		var e error
		out, e = run(tx)
		return e
	})
	if err != nil {
		if errors.Is(err, errHandoverBlocked) && failedRecord != nil {
			_ = db.Create(failedRecord).Error
			return nil, catalog.ErrConflict
		}
		return nil, err
	}
	return out, nil
}

// @Summary A60 扫码确认交货
// @Tags 后台履约
// @Security AdminBearer
// @Accept json
// @Param Idempotency-Key header string false "幂等键"
// @Param body body ScanVerifyRequest true "提货码"
// @Success 200 {object} catalog.Response{data=Verification}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/verifications/scan [post]
func adminScanVerify(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	var in ScanVerifyRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in.Code = strings.TrimSpace(in.Code)
	in.Remark = strings.TrimSpace(in.Remark)
	if in.Code == "" || len(in.Code) > 64 || utf8.RuneCountInString(in.Remark) > 512 {
		return nil, catalog.ErrInvalid
	}
	return executeHandover(c, db, sc, "A60", handoverInput{
		Method: MethodScan,
		Code:   in.Code,
		Reason: in.Remark,
	})
}

// @Summary A61 主管直接核销（必须注明依据）
// @Tags 后台履约
// @Security AdminBearer
// @Accept json
// @Param Idempotency-Key header string false "幂等键"
// @Param body body DirectVerifyRequest true "订单标识、查验依据与原因"
// @Success 200 {object} catalog.Response{data=Verification}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/verifications/direct [post]
func adminDirectVerify(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	var in DirectVerifyRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in.OrderNo = strings.TrimSpace(in.OrderNo)
	in.Evidence = strings.TrimSpace(in.Evidence)
	in.Reason = strings.TrimSpace(in.Reason)
	if (in.OrderID == 0 && in.OrderNo == "") ||
		in.Evidence == "" || utf8.RuneCountInString(in.Evidence) > 512 ||
		in.Reason == "" || utf8.RuneCountInString(in.Reason) > 512 {
		return nil, catalog.ErrInvalid
	}
	return executeHandover(c, db, sc, "A61", handoverInput{
		Method:   MethodDirect,
		OrderID:  in.OrderID,
		OrderNo:  in.OrderNo,
		Evidence: in.Evidence,
		Reason:   in.Reason,
	})
}

// @Summary A59 核销记录及失败原因
// @Tags 后台履约
// @Security AdminBearer
// @Param group_id query int false "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Param order_id query int false "订单 ID"
// @Param order_no query string false "订单号"
// @Param method query string false "scan 或 direct"
// @Param result query string false "success 或 failed"
// @Param from query string false "核销时间（含，RFC3339）"
// @Param to query string false "核销时间（不含，RFC3339）"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Verification}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/verifications [get]
func adminVerifications(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	q := sc.apply(db.Model(&Verification{}))
	q, err = filterIDs(c, q, "group_id", "pickup_point_id", "order_id")
	if err != nil {
		return nil, err
	}
	if no := strings.TrimSpace(c.Query("order_no")); no != "" {
		q = q.Where("order_no = ?", no)
	}
	switch m := c.Query("method"); m {
	case "":
	case MethodScan, MethodDirect:
		q = q.Where("method = ?", m)
	default:
		return nil, catalog.ErrInvalid
	}
	switch r := c.Query("result"); r {
	case "":
	case VerifySuccess, VerifyFailed:
		q = q.Where("result = ?", r)
	default:
		return nil, catalog.ErrInvalid
	}
	q, err = window(c, q, "verified_at")
	if err != nil {
		return nil, err
	}
	var rows []Verification
	page, err := catalog.Paginate(c, q.Order("verified_at DESC"), &rows)
	for i := range rows {
		rows[i] = rows[i].present()
	}
	return page, err
}

type VerificationExceptionRequest struct {
	Note string `json:"note"`
}

// @Summary A62 追加核销异常说明（不改写核销结果）
// @Tags 后台履约
// @Security AdminBearer
// @Accept json
// @Param id path int true "核销记录 ID"
// @Param body body VerificationExceptionRequest true "异常说明"
// @Success 200 {object} catalog.Response{data=Verification}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/verifications/{id}/exceptions [post]
func adminAppendVerificationException(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	var in VerificationExceptionRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in.Note = strings.TrimSpace(in.Note)
	if in.Note == "" || utf8.RuneCountInString(in.Note) > 512 {
		return nil, catalog.ErrInvalid
	}

	var out Verification
	err = db.Transaction(func(tx *gorm.DB) error {
		var v Verification
		if err := tx.Clauses(writeLock).Take(&v, id).Error; err != nil {
			return err
		}
		if err := sc.allowPoint(v.PickupPointID); err != nil {
			return err
		}
		entry := fmt.Sprintf("[%s admin=%d] %s", tx.NowFunc().In(beijing).Format(time.RFC3339), sc.AdminID, in.Note)
		nextNote := entry
		if v.ExceptionNote != "" {
			nextNote = v.ExceptionNote + "\n" + entry
		}
		if err := one(tx.Model(&v).Update("exception_note", nextNote)); err != nil {
			return err
		}
		v.ExceptionNote = nextNote
		if err := catalog.Audit(c, tx, "verification", v.ID, "verification.exception",
			fmt.Sprintf("result=%s", v.Result),
			fmt.Sprintf("note_len=%d", len(nextNote))); err != nil {
			return err
		}
		out = v.present()
		return nil
	})
	return out, err
}

type UserVerificationEntry struct {
	OrderID        uint64     `json:"order_id"`
	OrderNo        string     `json:"order_no"`
	GroupID        uint64     `json:"group_id"`
	PickupPointID  uint64     `json:"pickup_point_id"`
	Status         string     `json:"status"`
	DueQty         int64      `json:"due_qty"`
	DeliveredQty   int64      `json:"delivered_qty"`
	VerificationID *uint64    `json:"verification_id,omitempty"`
	Method         string     `json:"method,omitempty"`
	VerifiedAt     *time.Time `json:"verified_at,omitempty"`
}

// @Summary C40 本人待核销及已核销订单
// @Tags 小程序履约
// @Security UserBearer
// @Param status query string false "ready 或 completed"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]UserVerificationEntry}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /api/v1/verifications [get]
func userVerifications(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	q := db.Model(&trade.Order{}).Where("user_id = ?", uid)
	switch s := c.Query("status"); s {
	case "":
		q = q.Where("status IN ?", []string{trade.Ready, trade.Completed})
	case trade.Ready, trade.Completed:
		q = q.Where("status = ?", s)
	default:
		return nil, catalog.ErrInvalid
	}
	var orders []trade.Order
	page, err := catalog.Paginate(c, q.Order("updated_at DESC"), &orders)
	if err != nil {
		return nil, err
	}
	entries := make([]UserVerificationEntry, 0, len(orders))
	if len(orders) > 0 {
		ids := make([]uint64, len(orders))
		for i, o := range orders {
			ids[i] = o.ID
		}
		var items []trade.Item
		if err := db.Where("order_id IN ?", ids).Find(&items).Error; err != nil {
			return nil, err
		}
		dueMap := map[uint64]int64{}
		delMap := map[uint64]int64{}
		for _, it := range items {
			dueMap[it.OrderID] += it.Quantity - it.RefundedQty - it.DeliveredQty
			delMap[it.OrderID] += it.DeliveredQty
		}
		var verifs []Verification
		if err := db.Where("success_order_id IN ?", ids).Find(&verifs).Error; err != nil {
			return nil, err
		}
		vMap := make(map[uint64]Verification, len(verifs))
		for _, v := range verifs {
			vMap[v.OrderID] = v.present()
		}
		for _, o := range orders {
			e := UserVerificationEntry{
				OrderID:       o.ID,
				OrderNo:       o.OrderNo,
				GroupID:       o.GroupID,
				PickupPointID: o.PickupPointID,
				Status:        o.Status,
				DueQty:        dueMap[o.ID],
				DeliveredQty:  delMap[o.ID],
			}
			if v, ok := vMap[o.ID]; ok {
				vid := v.ID
				vt := v.VerifiedAt
				e.VerificationID = &vid
				e.Method = v.Method
				e.VerifiedAt = &vt
			}
			entries = append(entries, e)
		}
	}
	page.List = entries
	return page, nil
}

type VerificationDetail struct {
	Verification
	Items []trade.Item `json:"items"`
}

// @Summary C41 核销详情
// @Tags 小程序履约
// @Security UserBearer
// @Param id path int true "核销记录 ID"
// @Success 200 {object} catalog.Response{data=VerificationDetail}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /api/v1/verifications/{id} [get]
func userVerificationDetail(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	uid := c.GetUint64("user_id")
	var v Verification
	if err := db.Where("id = ? AND user_id = ? AND result = ?", id, uid, VerifySuccess).Take(&v).Error; err != nil {
		return nil, err
	}
	var items []trade.Item
	if err := db.Where("order_id = ?", v.OrderID).Order("sku_id").Find(&items).Error; err != nil {
		return nil, err
	}
	return VerificationDetail{Verification: v.present(), Items: items}, nil
}

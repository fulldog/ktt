package refund

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

type service struct {
	channel wxpay.Refunds
}

func Routes(channel wxpay.Refunds) []endpoint.Route {
	s := service{channel: channel}
	return []endpoint.Route{
		{Code: "C36", Method: "POST", Path: "/orders/:id/refunds", Name: "申请全额或部分退款", Handler: userApply},
		{Code: "C37", Method: "GET", Path: "/orders/:id/refunds", Name: "本单退款及可退余额", Handler: userOrderRefunds},
		{Code: "A56", Method: "GET", Path: "/refunds", Name: "退款申请及渠道状态", Handler: adminListRefunds},
		{Code: "A57", Method: "POST", Path: "/orders/:id/refunds", Name: "平台按行发起退款", Handler: adminApply},
		{Code: "A58", Method: "GET", Path: "/reconciliations", Name: "日结汇总", Handler: listReconciliations},
		{Code: "A120", Method: "POST", Path: "/refunds/:id/review", Name: "审核退款并提交渠道", Handler: s.review},
		{Code: "A121", Method: "GET", Path: "/reconciliations/:id/differences", Name: "逐笔对账差异", Handler: listDifferences},
		{Code: "A122", Method: "PATCH", Path: "/reconciliation-differences/:id", Name: "分派记录证据及复核", Handler: updateDifference},
		{Code: "A125", Method: "POST", Path: "/groups/:id/cancel", Name: "主管确认取消团并列出待退单", Handler: cancelGroup},
	}
}

// ApplyLine specifies one order item and quantity. Client-supplied amounts are rejected.
type ApplyLine struct {
	OrderItemID  uint64 `json:"order_item_id"`
	Quantity     int64  `json:"quantity"`
	AdjustmentNo string `json:"adjustment_no"`
}

type ApplyRequest struct {
	Items        []ApplyLine `json:"items"`
	Reason       string      `json:"reason"`
	AdjustmentNo string      `json:"adjustment_no"`
}

type RefundView struct {
	Refund
	Items []Item `json:"items"`
}

type RefundableItem struct {
	OrderItemID     uint64 `json:"order_item_id"`
	SKUID           uint64 `json:"sku_id"`
	ProductName     string `json:"product_name"`
	Quantity        int64  `json:"quantity"`
	RefundedQty     int64  `json:"refunded_qty"`
	RefundingQty    int64  `json:"refunding_qty"`
	DeliveredQty    int64  `json:"delivered_qty"`
	RefundableQty   int64  `json:"refundable_qty"`
	RefundableCents int64  `json:"refundable_cents"`
}

type OrderRefundSummary struct {
	OrderID         uint64           `json:"order_id"`
	OrderNo         string           `json:"order_no"`
	OrderStatus     string           `json:"order_status"`
	RefundStatus    string           `json:"refund_status"`
	RefundClear     bool             `json:"refund_clear"`
	PaidCents       int64            `json:"paid_cents"`
	RefundedCents   int64            `json:"refunded_cents"`
	RefundingCents  int64            `json:"refunding_cents"`
	RefundableCents int64            `json:"refundable_cents"`
	Items           []RefundableItem `json:"items"`
	Refunds         []RefundView     `json:"refunds"`
}

// @Summary C36 申请全额或部分退款
// @Tags 小程序退款
// @Security UserBearer
// @Accept json
// @Param Idempotency-Key header string true "幂等键"
// @Param id path int true "订单 ID"
// @Param body body ApplyRequest true "退款明细（仅件数，不接受金额）"
// @Success 200 {object} catalog.Response{data=RefundView}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/orders/{id}/refunds [post]
func userApply(c *gin.Context, db *gorm.DB) (any, error) {
	return apply(c, db, false)
}

// @Summary A57 平台按行发起退款
// @Tags 后台退款
// @Security AdminBearer
// @Accept json
// @Param Idempotency-Key header string true "幂等键"
// @Param id path int true "订单 ID"
// @Param body body ApplyRequest true "退款明细（仅件数，不接受金额）"
// @Success 200 {object} catalog.Response{data=RefundView}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/orders/{id}/refunds [post]
func adminApply(c *gin.Context, db *gorm.DB) (any, error) {
	return apply(c, db, true)
}

func normalizeApply(in ApplyRequest) (ApplyRequest, error) {
	if len(in.Items) == 0 || len(in.Items) > 500 {
		return in, catalog.ErrInvalid
	}
	in.Reason = strings.TrimSpace(in.Reason)
	in.AdjustmentNo = strings.TrimSpace(in.AdjustmentNo)
	if utf8.RuneCountInString(in.Reason) > 256 || len(in.AdjustmentNo) > 64 {
		return in, catalog.ErrInvalid
	}
	seen := make(map[uint64]bool, len(in.Items))
	lines := make([]ApplyLine, len(in.Items))
	for i, l := range in.Items {
		l.AdjustmentNo = strings.TrimSpace(l.AdjustmentNo)
		if l.AdjustmentNo == "" {
			l.AdjustmentNo = in.AdjustmentNo
		}
		if l.OrderItemID == 0 || l.Quantity <= 0 || seen[l.OrderItemID] || len(l.AdjustmentNo) > 64 {
			return in, catalog.ErrInvalid
		}
		seen[l.OrderItemID] = true
		lines[i] = l
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].OrderItemID < lines[j].OrderItemID })
	in.Items = lines
	return in, nil
}

func apply(c *gin.Context, db *gorm.DB, isAdmin bool) (any, error) {
	orderID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		return nil, catalog.ErrInvalid
	}
	var in ApplyRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in, err = normalizeApply(in)
	if err != nil {
		return nil, err
	}

	actorType, op := "user", "C36"
	actorID := c.GetUint64("user_id")
	var adm adminIdentity
	if isAdmin {
		actorType, op = "admin", "A57"
		adm, err = loadAdmin(c, db)
		if err != nil {
			return nil, err
		}
		actorID = adm.ID
	} else if actorID == 0 {
		return nil, endpoint.ErrForbidden
	}

	payload, err := json.Marshal(struct {
		OrderID uint64       `json:"order_id"`
		Input   ApplyRequest `json:"input"`
	}{OrderID: orderID, Input: in})
	if err != nil {
		return nil, err
	}

	ref, err := foundation.Do(c.Request.Context(), db, foundation.Request{
		ActorType:  actorType,
		ActorID:    actorID,
		Operation:  op,
		RequestKey: key,
		Payload:    payload,
	}, func(tx *gorm.DB) (string, error) {
		// Lock order in the canonical order: group -> order -> items (by sku_id ASC).
		_, o, orderItems, err := trade.LockOrder(tx, orderID)
		if err != nil {
			return "", err
		}
		if isAdmin {
			if !adm.crossPoint() && o.PickupPointID != adm.PickupPointID {
				return "", gorm.ErrRecordNotFound
			}
		} else if o.UserID != actorID {
			return "", gorm.ErrRecordNotFound
		}
		if o.Status != trade.Paid && o.Status != trade.Ready {
			return "", catalog.ErrConflict
		}
		if o.PaidCents <= 0 || o.PaidCents != o.PayableCents {
			return "", catalog.ErrConflict
		}
		var p trade.Payment
		if err := tx.Clauses(readLock).Where("order_id = ?", o.ID).Take(&p).Error; err != nil {
			return "", err
		}
		if p.Status != trade.PaymentSuccess || p.Late {
			return "", catalog.ErrConflict
		}
		if _, err := p.ChannelPayment(); err != nil {
			return "", catalog.ErrConflict
		}

		byID := make(map[uint64]trade.Item, len(orderItems))
		for _, it := range orderItems {
			byID[it.ID] = it
		}
		occupied, usedAdj, err := occupiedUnits(tx, o.ID)
		if err != nil {
			return "", err
		}

		var allocs []trade.Alloc
		itemIDs := make([]uint64, len(in.Items))
		for i, l := range in.Items {
			itemIDs[i] = l.OrderItemID
		}
		if err := tx.Clauses(readLock).Where("order_item_id IN ?", itemIDs).
			Order("order_item_id, unit_seq").Find(&allocs).Error; err != nil {
			return "", err
		}
		allocByItem := make(map[uint64][]trade.Alloc, len(in.Items))
		for _, a := range allocs {
			allocByItem[a.OrderItemID] = append(allocByItem[a.OrderItemID], a)
		}

		var totalCents int64
		refundItems := make([]Item, 0, len(in.Items))
		for _, reqLine := range in.Items {
			it, ok := byID[reqLine.OrderItemID]
			if !ok {
				return "", catalog.ErrConflict
			}
			if it.DeliveredQty != 0 || reqLine.Quantity > it.Quantity-it.RefundedQty-it.RefundingQty {
				return "", catalog.ErrConflict
			}
			if reqLine.AdjustmentNo != "" && usedAdj[adjKey{itemID: it.ID, no: reqLine.AdjustmentNo}] {
				return "", catalog.ErrConflict
			}
			occ := occupied[it.ID]
			var seqs []int64
			var lineCents int64
			for _, a := range allocByItem[it.ID] {
				if occ[a.UnitSeq] {
					continue
				}
				seqs = append(seqs, a.UnitSeq)
				lineCents += a.NetCents
				if int64(len(seqs)) == reqLine.Quantity {
					break
				}
			}
			if int64(len(seqs)) != reqLine.Quantity || lineCents <= 0 {
				return "", catalog.ErrConflict
			}
			totalCents += lineCents
			refundItems = append(refundItems, Item{
				OrderID:      o.ID,
				OrderItemID:  it.ID,
				SKUID:        it.SKUID,
				UnitSeqs:     seqs,
				Quantity:     reqLine.Quantity,
				AmountCents:  lineCents,
				AdjustmentNo: reqLine.AdjustmentNo,
			})
		}
		if totalCents <= 0 || o.RefundedCents+o.RefundingCents+totalCents > o.PaidCents {
			return "", catalog.ErrConflict
		}

		now := tx.NowFunc().UTC()
		rno, err := newRefundNo(now)
		if err != nil {
			return "", err
		}
		r := Refund{
			RefundNo:      rno,
			OrderID:       o.ID,
			PaymentID:     p.ID,
			GroupID:       o.GroupID,
			PickupPointID: o.PickupPointID,
			UserID:        o.UserID,
			Initiator:     actorType,
			InitiatorID:   actorID,
			Kind:          KindNormal,
			Status:        StatusPending,
			AmountCents:   totalCents,
			Reason:        in.Reason,
			AdjustmentNo:  in.AdjustmentNo,
			NextQueryAt:   now,
		}
		if err := tx.Create(&r).Error; err != nil {
			return "", err
		}
		for i := range refundItems {
			refundItems[i].RefundID = r.ID
			if err := tx.Create(&refundItems[i]).Error; err != nil {
				return "", err
			}
			if err := one(tx.Model(&trade.Item{}).
				Where("id = ? AND order_id = ? AND delivered_qty = 0 AND quantity - refunded_qty - refunding_qty >= ?",
					refundItems[i].OrderItemID, o.ID, refundItems[i].Quantity).
				Update("refunding_qty", gorm.Expr("refunding_qty + ?", refundItems[i].Quantity))); err != nil {
				return "", err
			}
		}
		o.RefundingCents += totalCents
		nextStatus, err := recomputeOrderRefundStatus(tx, o)
		if err != nil {
			return "", err
		}
		if err := one(tx.Model(&trade.Order{}).
			Where("id = ? AND status IN ? AND paid_cents - refunded_cents - refunding_cents >= ?",
				o.ID, []string{trade.Paid, trade.Ready}, totalCents).
			Updates(map[string]any{
				"refunding_cents": gorm.Expr("refunding_cents + ?", totalCents),
				"refund_status":   nextStatus,
			})); err != nil {
			return "", err
		}
		if err := writeAudit(tx, actorType, actorID, "refund", r.ID, "refund.apply",
			o.RefundStatus, fmt.Sprintf("status=%s amount=%d refund_no=%s", r.Status, r.AmountCents, r.RefundNo),
			in.Reason, traceID(c)); err != nil {
			return "", err
		}
		return strconv.FormatUint(r.ID, 10), nil
	})
	if err != nil {
		return nil, err
	}
	id, err := strconv.ParseUint(ref, 10, 64)
	if err != nil {
		return nil, err
	}
	return loadRefundView(db, id)
}

type adjKey struct {
	itemID uint64
	no     string
}

func occupiedUnits(tx *gorm.DB, orderID uint64) (map[uint64]map[int64]bool, map[adjKey]bool, error) {
	var rows []Item
	err := tx.Clauses(readLock).Table("t_refund_item AS ri").
		Joins("JOIN t_refund r ON r.id = ri.refund_id").
		Where("ri.order_id = ? AND r.status IN ?", orderID, []string{StatusPending, StatusProcessing, StatusAbnormal, StatusSuccess}).
		Find(&rows).Error
	if err != nil {
		return nil, nil, err
	}
	occ := make(map[uint64]map[int64]bool)
	adj := make(map[adjKey]bool)
	for _, ri := range rows {
		m := occ[ri.OrderItemID]
		if m == nil {
			m = make(map[int64]bool)
			occ[ri.OrderItemID] = m
		}
		for _, seq := range ri.UnitSeqs {
			m[seq] = true
		}
		if ri.AdjustmentNo != "" {
			adj[adjKey{itemID: ri.OrderItemID, no: ri.AdjustmentNo}] = true
		}
	}
	return occ, adj, nil
}

func recomputeOrderRefundStatus(tx *gorm.DB, o trade.Order) (string, error) {
	if o.RefundStatus == trade.RefundLate && o.Status == trade.Cancelled {
		if o.RefundedCents == o.PaidCents && o.PaidCents > 0 {
			return trade.RefundFull, nil
		}
		return trade.RefundLate, nil
	}
	var statuses []string
	if err := tx.Clauses(readLock).Model(&Refund{}).
		Where("order_id = ? AND status IN ?", o.ID, []string{StatusPending, StatusProcessing, StatusAbnormal}).
		Pluck("status", &statuses).Error; err != nil {
		return "", err
	}
	hasPending, hasProcessing := false, false
	for _, s := range statuses {
		switch s {
		case StatusAbnormal:
			return StatusAbnormal, nil
		case StatusProcessing:
			hasProcessing = true
		case StatusPending:
			hasPending = true
		}
	}
	if hasProcessing {
		return StatusProcessing, nil
	}
	if hasPending {
		return StatusPending, nil
	}
	if o.RefundingCents > 0 {
		return StatusProcessing, nil
	}
	if o.RefundedCents == 0 {
		return trade.RefundNone, nil
	}
	if o.RefundedCents < o.PaidCents {
		return trade.RefundPartial, nil
	}
	return trade.RefundFull, nil
}

func loadRefundView(db *gorm.DB, id uint64) (RefundView, error) {
	var v RefundView
	if err := db.Take(&v.Refund, id).Error; err != nil {
		return v, err
	}
	v.Refund.present()
	if err := db.Where("refund_id = ?", id).Order("sku_id, id").Find(&v.Items).Error; err != nil {
		return v, err
	}
	return v, nil
}

func attachItems(db *gorm.DB, rows []Refund) ([]RefundView, error) {
	out := make([]RefundView, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]uint64, len(rows))
	for i := range rows {
		rows[i].present()
		ids[i] = rows[i].ID
		out[i] = RefundView{Refund: rows[i]}
	}
	var items []Item
	if err := db.Where("refund_id IN ?", ids).Order("sku_id, id").Find(&items).Error; err != nil {
		return nil, err
	}
	byRefund := make(map[uint64][]Item, len(rows))
	for _, it := range items {
		byRefund[it.RefundID] = append(byRefund[it.RefundID], it)
	}
	for i := range out {
		out[i].Items = byRefund[out[i].ID]
	}
	return out, nil
}

// @Summary C37 查询本单退款进度及可退余额
// @Tags 小程序退款
// @Security UserBearer
// @Param id path int true "订单 ID"
// @Success 200 {object} catalog.Response{data=OrderRefundSummary}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /api/v1/orders/{id}/refunds [get]
func userOrderRefunds(c *gin.Context, db *gorm.DB) (any, error) {
	orderID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	var out OrderRefundSummary
	err = db.Transaction(func(tx *gorm.DB) error {
		var o trade.Order
		if err := tx.Where("user_id = ?", uid).Take(&o, orderID).Error; err != nil {
			return err
		}
		var orderItems []trade.Item
		if err := tx.Where("order_id = ?", o.ID).Order("sku_id").Find(&orderItems).Error; err != nil {
			return err
		}
		occ, _, err := occupiedUnits(tx, o.ID)
		if err != nil {
			return err
		}
		var allocs []trade.Alloc
		if err := tx.Where("order_item_id IN (?)", tx.Model(&trade.Item{}).Select("id").Where("order_id = ?", o.ID)).
			Order("order_item_id, unit_seq").Find(&allocs).Error; err != nil {
			return err
		}
		allocByItem := make(map[uint64][]trade.Alloc, len(orderItems))
		for _, a := range allocs {
			allocByItem[a.OrderItemID] = append(allocByItem[a.OrderItemID], a)
		}
		canRefundOrder := o.Status == trade.Paid || o.Status == trade.Ready
		var totalRefundable int64
		items := make([]RefundableItem, 0, len(orderItems))
		for _, it := range orderItems {
			var remQty, remCents int64
			if canRefundOrder && it.DeliveredQty == 0 {
				m := occ[it.ID]
				for _, a := range allocByItem[it.ID] {
					if !m[a.UnitSeq] {
						remQty++
						remCents += a.NetCents
					}
				}
			}
			totalRefundable += remCents
			items = append(items, RefundableItem{
				OrderItemID:     it.ID,
				SKUID:           it.SKUID,
				ProductName:     it.ProductName,
				Quantity:        it.Quantity,
				RefundedQty:     it.RefundedQty,
				RefundingQty:    it.RefundingQty,
				DeliveredQty:    it.DeliveredQty,
				RefundableQty:   remQty,
				RefundableCents: remCents,
			})
		}
		var refunds []Refund
		if err := tx.Where("order_id = ?", o.ID).Order("created_at DESC, id DESC").Find(&refunds).Error; err != nil {
			return err
		}
		views, err := attachItems(tx, refunds)
		if err != nil {
			return err
		}
		out = OrderRefundSummary{
			OrderID:         o.ID,
			OrderNo:         o.OrderNo,
			OrderStatus:     o.Status,
			RefundStatus:    o.RefundStatus,
			RefundClear:     trade.RefundClear(o),
			PaidCents:       o.PaidCents,
			RefundedCents:   o.RefundedCents,
			RefundingCents:  o.RefundingCents,
			RefundableCents: totalRefundable,
			Items:           items,
			Refunds:         views,
		}
		return nil
	})
	return out, err
}

func filterUint64(c *gin.Context, q *gorm.DB, names ...string) (*gorm.DB, error) {
	for _, name := range names {
		if raw, ok := c.GetQuery(name); ok {
			id, err := strconv.ParseUint(raw, 10, 63)
			if err != nil || id == 0 {
				return nil, catalog.ErrInvalid
			}
			q = q.Where(map[string]any{name: id})
		}
	}
	return q, nil
}

func filterCreatedWindow(c *gin.Context, q *gorm.DB) (*gorm.DB, error) {
	var from time.Time
	for _, key := range []string{"from", "to"} {
		if raw, ok := c.GetQuery(key); ok {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return nil, catalog.ErrInvalid
			}
			if key == "from" {
				from = t
				q = q.Where("created_at >= ?", t.UTC())
			} else {
				if !from.Before(t) {
					return nil, catalog.ErrInvalid
				}
				q = q.Where("created_at < ?", t.UTC())
			}
		}
	}
	return q, nil
}

// @Summary A56 查询退款申请及渠道状态
// @Tags 后台退款
// @Security AdminBearer
// @Param order_id query int false "订单 ID"
// @Param group_id query int false "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Param user_id query int false "用户 ID"
// @Param refund_no query string false "商户退款号"
// @Param channel_refund_id query string false "微信退款号"
// @Param adjustment_no query string false "缺货调整关联号"
// @Param status query string false "pending|processing|success|rejected|failed|abnormal"
// @Param open query bool false "仅未结退款（pending/processing/abnormal）"
// @Param kind query string false "normal|late"
// @Param from query string false "创建时间（含，RFC3339）"
// @Param to query string false "创建时间（不含，RFC3339）"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]RefundView}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/refunds [get]
func adminListRefunds(c *gin.Context, db *gorm.DB) (any, error) {
	adm, err := loadAdmin(c, db)
	if err != nil {
		return nil, err
	}
	q := db.Model(&Refund{})
	if !adm.crossPoint() {
		q = q.Where("pickup_point_id = ?", adm.PickupPointID)
	}
	q, err = filterUint64(c, q, "order_id", "group_id", "pickup_point_id", "user_id")
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"refund_no", "channel_refund_id", "adjustment_no"} {
		if raw := c.Query(name); raw != "" {
			q = q.Where(map[string]any{name: raw})
		}
	}
	switch s := c.Query("status"); s {
	case "":
	case StatusPending, StatusProcessing, StatusSuccess, StatusRejected, StatusFailed, StatusAbnormal:
		q = q.Where("status = ?", s)
	default:
		return nil, catalog.ErrInvalid
	}
	switch raw := c.Query("open"); raw {
	case "", "false":
	case "true":
		q = q.Where("status IN ?", []string{StatusPending, StatusProcessing, StatusAbnormal})
	default:
		return nil, catalog.ErrInvalid
	}
	switch k := c.Query("kind"); k {
	case "":
	case KindNormal, KindLate:
		q = q.Where("kind = ?", k)
	default:
		return nil, catalog.ErrInvalid
	}
	q, err = filterCreatedWindow(c, q)
	if err != nil {
		return nil, err
	}
	var rows []Refund
	page, err := catalog.Paginate(c, q.Order("created_at DESC"), &rows)
	if err != nil {
		return nil, err
	}
	views, err := attachItems(db, rows)
	if err != nil {
		return nil, err
	}
	page.List = views
	return page, nil
}

type ReviewRequest struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// @Summary A120 审核退款申请，通过后提交微信原路退或注明拒绝原因
// @Tags 后台退款
// @Security AdminBearer
// @Accept json
// @Param id path int true "退款 ID"
// @Param body body ReviewRequest true "approve 或 reject"
// @Success 200 {object} catalog.Response{data=RefundView}
// @Failure 400,401,403,404,409,500,503 {object} catalog.Response
// @Router /admin/v1/refunds/{id}/review [post]
func (s service) review(c *gin.Context, db *gorm.DB) (any, error) {
	refundID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var in ReviewRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in.Action = strings.TrimSpace(in.Action)
	in.Reason = strings.TrimSpace(in.Reason)
	if (in.Action != "approve" && in.Action != "reject") || utf8.RuneCountInString(in.Reason) > 256 {
		return nil, catalog.ErrInvalid
	}
	if in.Action == "reject" && in.Reason == "" {
		return nil, catalog.ErrInvalid
	}
	adm, err := loadAdmin(c, db)
	if err != nil {
		return nil, err
	}

	var ref Refund
	if err := db.Select("id, order_id, pickup_point_id").Take(&ref, refundID).Error; err != nil {
		return nil, err
	}
	if !adm.crossPoint() && ref.PickupPointID != adm.PickupPointID {
		return nil, gorm.ErrRecordNotFound
	}

	var wxReq wxpay.RefundRequest
	var lease time.Time
	tr := traceID(c)

	err = db.Transaction(func(tx *gorm.DB) error {
		g, o, _, err := trade.LockOrder(tx, ref.OrderID)
		if err != nil {
			return err
		}
		if !adm.crossPoint() && o.PickupPointID != adm.PickupPointID {
			return gorm.ErrRecordNotFound
		}
		var r Refund
		if err := tx.Clauses(writeLock).Where("order_id = ?", o.ID).Take(&r, refundID).Error; err != nil {
			return err
		}
		if r.Kind != KindNormal || r.Status != StatusPending {
			return catalog.ErrConflict
		}
		now := tx.NowFunc().UTC().Truncate(time.Millisecond)
		if in.Action == "reject" {
			var rItems []Item
			if err := tx.Clauses(readLock).Where("refund_id = ?", r.ID).Order("sku_id").Find(&rItems).Error; err != nil {
				return err
			}
			if err := one(tx.Model(&r).Where("status = ?", StatusPending).Updates(map[string]any{
				"status":        StatusRejected,
				"reviewer_id":   adm.ID,
				"reviewed_at":   now,
				"reject_reason": in.Reason,
			})); err != nil {
				return err
			}
			for _, ri := range rItems {
				if err := one(tx.Model(&trade.Item{}).
					Where("id = ? AND order_id = ? AND refunding_qty >= ?", ri.OrderItemID, o.ID, ri.Quantity).
					Update("refunding_qty", gorm.Expr("refunding_qty - ?", ri.Quantity))); err != nil {
					return err
				}
			}
			o.RefundingCents -= r.AmountCents
			nextStatus, err := recomputeOrderRefundStatus(tx, o)
			if err != nil {
				return err
			}
			if err := one(tx.Model(&trade.Order{}).
				Where("id = ? AND refunding_cents >= ?", o.ID, r.AmountCents).
				Updates(map[string]any{
					"refunding_cents": gorm.Expr("refunding_cents - ?", r.AmountCents),
					"refund_status":   nextStatus,
				})); err != nil {
				return err
			}
			if err := writeAudit(tx, "admin", adm.ID, "refund", r.ID, "refund.reject",
				StatusPending, StatusRejected, in.Reason, tr); err != nil {
				return err
			}
			_, err = trade.Reevaluate(tx, g.ID)
			return err
		}

		// Approve: channel must be enabled; persist processing before calling WeChat.
		if !available(s.channel) {
			return endpoint.ErrUnavailable
		}
		if o.Status != trade.Paid && o.Status != trade.Ready {
			return catalog.ErrConflict
		}
		var p trade.Payment
		if err := tx.Clauses(readLock).Take(&p, r.PaymentID).Error; err != nil {
			return err
		}
		cp, err := p.ChannelPayment()
		if err != nil || r.AmountCents <= 0 || r.AmountCents > cp.Total {
			return catalog.ErrConflict
		}
		lease = now.Add(90 * time.Second)
		if err := one(tx.Model(&r).Where("status = ?", StatusPending).Updates(map[string]any{
			"status":        StatusProcessing,
			"reviewer_id":   adm.ID,
			"reviewed_at":   now,
			"next_query_at": lease,
		})); err != nil {
			return err
		}
		nextStatus, err := recomputeOrderRefundStatus(tx, o)
		if err != nil {
			return err
		}
		if err := one(tx.Model(&trade.Order{}).Where("id = ?", o.ID).
			Update("refund_status", nextStatus)); err != nil {
			return err
		}
		if err := writeAudit(tx, "admin", adm.ID, "refund", r.ID, "refund.approve",
			StatusPending, StatusProcessing, in.Reason, tr); err != nil {
			return err
		}
		wxReq = buildWXRequest(cp, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if in.Action == "reject" {
		return loadRefundView(db, refundID)
	}

	// Outbound call outside all DB locks. Unknown failure keeps holds for Tick query.
	res, err := s.channel.Refund(c.Request.Context(), wxReq)
	if err != nil {
		_ = db.Model(&Refund{}).
			Where("id = ? AND status = ? AND next_query_at = ?", refundID, StatusProcessing, lease).
			Updates(map[string]any{
				"query_failures": gorm.Expr("query_failures + 1"),
				"next_query_at":  db.NowFunc().UTC().Add(time.Minute),
			}).Error
		return nil, endpoint.ErrUnavailable
	}
	if err := applyChannelResult(db, res, tr); err != nil {
		return nil, err
	}
	return loadRefundView(db, refundID)
}

func lookupRefundRequest(db *gorm.DB, outRefundNo string) (wxpay.RefundRequest, error) {
	var r Refund
	if err := db.Where("refund_no = ?", outRefundNo).Take(&r).Error; err != nil {
		return wxpay.RefundRequest{}, err
	}
	if r.RefundNo != outRefundNo {
		return wxpay.RefundRequest{}, wxpay.ErrMismatch
	}
	var p trade.Payment
	if err := db.Take(&p, r.PaymentID).Error; err != nil {
		return wxpay.RefundRequest{}, err
	}
	cp, err := p.ChannelPayment()
	if err != nil {
		return wxpay.RefundRequest{}, err
	}
	return buildWXRequest(cp, r), nil
}

// @Summary CB02 微信退款验签解密通知（独立渠道认证）
// @Tags 微信支付
// @Accept json
// @Param Wechatpay-Signature header string true "微信支付签名"
// @Param Wechatpay-Serial header string true "公钥 ID"
// @Param Wechatpay-Timestamp header string true "时间戳"
// @Param Wechatpay-Nonce header string true "随机串"
// @Success 204 "已入账或幂等重放"
// @Failure 401,500,503 {object} map[string]string
// @Router /pay/wechat/refund-notify [post]
func Callback(db *gorm.DB, channel wxpay.Refunds) gin.HandlerFunc {
	return func(c *gin.Context) {
		fail := func(code int) { c.JSON(code, gin.H{"code": "FAIL", "message": "未确认退款"}) }
		if !available(channel) {
			fail(http.StatusServiceUnavailable)
			return
		}
		ctx := c.Request.Context()
		result, err := channel.RefundNotify(ctx, c.Request, func(ctx context.Context, no string) (wxpay.RefundRequest, error) {
			return lookupRefundRequest(db.WithContext(ctx), no)
		})
		if errors.Is(err, wxpay.ErrNotify) {
			fail(http.StatusUnauthorized)
			return
		}
		if err != nil || applyChannelResult(db.WithContext(ctx), result, traceID(c)) != nil {
			fail(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

// applyChannelResult is the single idempotent settlement path shared by A120, CB02 and Tick.
func applyChannelResult(db *gorm.DB, res wxpay.Refund, trace string) error {
	if res.OutRefundNo == "" || res.RefundID == "" || res.Amount <= 0 {
		return wxpay.ErrMismatch
	}
	var ref Refund
	if err := db.Select("id, order_id").Where("refund_no = ?", res.OutRefundNo).Take(&ref).Error; err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		g, o, orderItems, err := trade.LockOrder(tx, ref.OrderID)
		if err != nil {
			return err
		}
		var r Refund
		if err := tx.Clauses(writeLock).Where("order_id = ?", o.ID).Take(&r, ref.ID).Error; err != nil {
			return err
		}
		var p trade.Payment
		if err := tx.Clauses(readLock).Take(&p, r.PaymentID).Error; err != nil {
			return err
		}
		if r.RefundNo != res.OutRefundNo || r.AmountCents != res.Amount ||
			p.OutTradeNo != res.Payment.OutTradeNo || p.AmountCents != res.Payment.Total ||
			p.TransactionID == nil || *p.TransactionID != res.Payment.TransactionID {
			return wxpay.ErrMismatch
		}
		if r.ChannelRefundID != nil && *r.ChannelRefundID != res.RefundID {
			return wxpay.ErrMismatch
		}

		// Idempotent replay checks for already-settled refunds.
		switch r.Status {
		case StatusSuccess:
			if res.Status == "SUCCESS" && r.ChannelRefundID != nil && *r.ChannelRefundID == res.RefundID &&
				r.SuccessTime != nil && r.SuccessTime.Equal(res.SuccessTime.UTC().Truncate(time.Millisecond)) {
				return nil
			}
			return wxpay.ErrMismatch
		case StatusFailed:
			if res.Status == "CLOSED" {
				return nil
			}
			return catalog.ErrConflict
		case StatusAbnormal:
			if res.Status == "ABNORMAL" {
				return nil
			}
			if res.Status != "SUCCESS" && res.Status != "CLOSED" {
				return catalog.ErrConflict
			}
		case StatusProcessing:
		default:
			return catalog.ErrConflict
		}

		now := tx.NowFunc().UTC().Truncate(time.Millisecond)
		switch res.Status {
		case "PROCESSING":
			return one(tx.Model(&r).Where("status = ?", StatusProcessing).Updates(map[string]any{
				"channel_refund_id": res.RefundID,
				"channel_status":    "PROCESSING",
				"submitted":         true,
				"query_failures":    0,
				"next_query_at":     now.Add(time.Minute),
			}))

		case "ABNORMAL":
			if err := one(tx.Model(&r).Where("status = ?", StatusProcessing).Updates(map[string]any{
				"status":            StatusAbnormal,
				"channel_refund_id": res.RefundID,
				"channel_status":    "ABNORMAL",
				"submitted":         true,
				"query_failures":    0,
				"next_query_at":     now.Add(5 * time.Minute),
			})); err != nil {
				return err
			}
			// Disputed: keep all holds and block handover/procurement.
			if r.Kind == KindNormal {
				if err := one(tx.Model(&trade.Order{}).Where("id = ?", o.ID).
					Update("refund_status", StatusAbnormal)); err != nil {
					return err
				}
			}
			return writeAudit(tx, "system", 0, "refund", r.ID, "refund.abnormal",
				r.Status, StatusAbnormal, res.RefundID, trace)

		case "CLOSED":
			if err := one(tx.Model(&r).Where("status = ?", r.Status).Updates(map[string]any{
				"status":            StatusFailed,
				"channel_refund_id": res.RefundID,
				"channel_status":    "CLOSED",
				"submitted":         true,
				"query_failures":    0,
			})); err != nil {
				return err
			}
			if r.Kind == KindNormal {
				var rItems []Item
				if err := tx.Clauses(readLock).Where("refund_id = ?", r.ID).Order("sku_id").Find(&rItems).Error; err != nil {
					return err
				}
				for _, ri := range rItems {
					if err := one(tx.Model(&trade.Item{}).
						Where("id = ? AND order_id = ? AND refunding_qty >= ?", ri.OrderItemID, o.ID, ri.Quantity).
						Update("refunding_qty", gorm.Expr("refunding_qty - ?", ri.Quantity))); err != nil {
						return err
					}
				}
				o.RefundingCents -= r.AmountCents
				nextStatus, err := recomputeOrderRefundStatus(tx, o)
				if err != nil {
					return err
				}
				if err := one(tx.Model(&trade.Order{}).
					Where("id = ? AND refunding_cents >= ?", o.ID, r.AmountCents).
					Updates(map[string]any{
						"refunding_cents": gorm.Expr("refunding_cents - ?", r.AmountCents),
						"refund_status":   nextStatus,
					})); err != nil {
					return err
				}
			}
			if err := writeAudit(tx, "system", 0, "refund", r.ID, "refund.failed",
				r.Status, StatusFailed, res.RefundID, trace); err != nil {
				return err
			}
			_, err = trade.Reevaluate(tx, g.ID)
			return err

		case "SUCCESS":
			if res.SuccessTime.IsZero() {
				return wxpay.ErrMismatch
			}
			when := res.SuccessTime.UTC().Truncate(time.Millisecond)
			if r.Kind == KindLate {
				if o.Status != trade.Cancelled || !p.Late || r.AmountCents != o.PaidCents {
					return catalog.ErrConflict
				}
				if err := one(tx.Model(&r).Where("status = ?", r.Status).Updates(map[string]any{
					"status":            StatusSuccess,
					"channel_refund_id": res.RefundID,
					"channel_status":    "SUCCESS",
					"submitted":         true,
					"success_time":      when,
					"query_failures":    0,
				})); err != nil {
					return err
				}
				if err := one(tx.Model(&trade.Order{}).Where("id = ? AND status = ?", o.ID, trade.Cancelled).Updates(map[string]any{
					"refunded_cents":  o.PaidCents,
					"refunding_cents": 0,
					"refund_status":   trade.RefundFull,
				})); err != nil {
					return err
				}
				if err := tx.Model(&foundation.LocalMessage{}).
					Where("event_type = ? AND event_key = ?", trade.EventLatePayment, fmt.Sprintf("trade:late:%d", p.ID)).
					Updates(map[string]any{"status": foundation.MessageDone, "last_error": ""}).Error; err != nil {
					return err
				}
				if err := writeAudit(tx, "system", 0, "refund", r.ID, "refund.late_success",
					r.Status, StatusSuccess, res.RefundID, trace); err != nil {
					return err
				}
				_, err = trade.Reevaluate(tx, g.ID)
				return err
			}

			// Normal order refund settlement.
			var rItems []Item
			if err := tx.Clauses(readLock).Where("refund_id = ?", r.ID).Order("sku_id").Find(&rItems).Error; err != nil {
				return err
			}
			if len(rItems) == 0 {
				return catalog.ErrConflict
			}
			qtyByItem := make(map[uint64]int64, len(rItems))
			var unitKeys []marketing.UnitKey
			for _, ri := range rItems {
				qtyByItem[ri.OrderItemID] = ri.Quantity
				for _, seq := range ri.UnitSeqs {
					unitKeys = append(unitKeys, marketing.UnitKey{SKUID: ri.SKUID, Seq: seq})
				}
			}

			// Must call RestoreRefund BEFORE decrementing RefundingQty.
			beforeCutoff, err := trade.RestoreRefund(tx, o.ID, r.RefundNo, qtyByItem)
			if err != nil {
				return err
			}
			var mres marketing.RefundResult
			if o.MarketingEnabled {
				mres, err = marketing.Refund(tx, o.ID, r.RefundNo, unitKeys, beforeCutoff)
				if err != nil {
					return err
				}
				if mres.RefundCents != r.AmountCents {
					return catalog.ErrConflict
				}
			}

			if err := one(tx.Model(&r).Where("status = ?", r.Status).Updates(map[string]any{
				"status":            StatusSuccess,
				"channel_refund_id": res.RefundID,
				"channel_status":    "SUCCESS",
				"submitted":         true,
				"success_time":      when,
				"query_failures":    0,
			})); err != nil {
				return err
			}

			var remainingQty int64
			for _, it := range orderItems {
				q := qtyByItem[it.ID]
				newRefunded := it.RefundedQty + q
				remaining := it.Quantity - newRefunded
				remainingQty += remaining
				if q == 0 {
					continue
				}
				updates := map[string]any{
					"refunding_qty": gorm.Expr("refunding_qty - ?", q),
					"refunded_qty":  gorm.Expr("refunded_qty + ?", q),
				}
				if it.AllocatedQty > remaining {
					updates["allocated_qty"] = remaining
				}
				if err := one(tx.Model(&trade.Item{}).
					Where("id = ? AND order_id = ? AND refunding_qty >= ? AND quantity - refunded_qty >= ?",
						it.ID, o.ID, q, q).
					Updates(updates)); err != nil {
					return err
				}
			}

			o.RefundedCents += r.AmountCents
			o.RefundingCents -= r.AmountCents
			if o.MarketingEnabled {
				if mres.NetCents != o.PaidCents-o.RefundedCents || mres.Quantity != remainingQty {
					return catalog.ErrConflict
				}
			}

			nextStatus, err := recomputeOrderRefundStatus(tx, o)
			if err != nil {
				return err
			}
			orderUpdates := map[string]any{
				"refunded_cents":  o.RefundedCents,
				"refunding_cents": o.RefundingCents,
				"refund_status":   nextStatus,
			}
			if remainingQty == 0 && o.RefundedCents == o.PaidCents && o.RefundingCents == 0 {
				orderUpdates["refund_status"] = trade.RefundFull
				orderUpdates["status"] = trade.Cancelled
				orderUpdates["cancelled_at"] = now
			}
			if err := one(tx.Model(&trade.Order{}).
				Where("id = ? AND refunding_cents >= ?", o.ID, r.AmountCents).
				Updates(orderUpdates)); err != nil {
				return err
			}
			if err := writeAudit(tx, "system", 0, "refund", r.ID, "refund.success",
				r.Status, StatusSuccess, res.RefundID, trace); err != nil {
				return err
			}
			_, err = trade.Reevaluate(tx, g.ID)
			return err

		default:
			return wxpay.ErrChannel
		}
	})
}

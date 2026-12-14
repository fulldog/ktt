package report

import (
	"bytes"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/xuri/excelize/v2"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
)

const (
	xlsxContentType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	sheetDetail     = "订单明细"
	sheetSummary    = "订单汇总"
)

var detailHeaders = []string{
	"订单号",
	"团ID",
	"团名称",
	"自提点ID",
	"自提点",
	"下单用户ID",
	"用户昵称",
	"脱敏手机号",
	"订单状态",
	"退款状态",
	"创建时间(北京时间)",
	"支付时间(北京时间)",
	"核销时间(北京时间)",
	"最近退款成功时间(北京时间)",
	"渠道交易号",
	"SKU ID",
	"商品名称",
	"规格",
	"购买件数",
	"已退件数",
	"已交件数",
	"待提件数",
	"单价(分)",
	"行优惠(分)",
	"行净额(分)",
	"订单原价(分)",
	"订单优惠(分)",
	"订单应付(分)",
	"订单实付(分)",
	"订单已退(分)",
	"订单净额(分)",
}

var summaryHeaders = []string{
	"订单号",
	"团ID",
	"团名称",
	"自提点ID",
	"自提点",
	"下单用户ID",
	"用户昵称",
	"脱敏手机号",
	"订单状态",
	"退款状态",
	"件数合计",
	"已退件数",
	"已交件数",
	"待提件数",
	"订单原价(分)",
	"订单优惠(分)",
	"订单应付(分)",
	"订单实付(分)",
	"订单已退(分)",
	"订单净额(分)",
	"创建时间(北京时间)",
	"支付时间(北京时间)",
	"核销时间(北京时间)",
}

// @Summary A54 按筛选条件导出脱敏订单 Excel 明细
// @Tags 后台报表
// @Security AdminBearer
// @Produce application/vnd.openxmlformats-officedocument.spreadsheetml.sheet
// @Param group_id query int false "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Param user_id query int false "用户 ID"
// @Param order_no query string false "订单号"
// @Param status query string false "订单状态"
// @Param refund_status query string false "退款状态"
// @Param cancelled_group_pending_refund query bool false "仅取消团未全退订单"
// @Param from query string false "创建时间（含，RFC3339）"
// @Param to query string false "创建时间（不含，RFC3339）"
// @Success 200 {file} file "脱敏订单 Excel 文件"
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/order-exports [get]
func exportOrders(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := authorize(c, db, "A54")
	if err != nil {
		return nil, err
	}
	q, err := trade.AdminOrderQuery(c, db)
	if err != nil {
		return nil, err
	}

	var orders []trade.Order
	if err := q.Order("created_at DESC, id DESC").Find(&orders).Error; err != nil {
		return nil, err
	}

	orderIDs := make([]uint64, len(orders))
	userIDSet := make(map[uint64]struct{}, len(orders))
	pointIDSet := make(map[uint64]struct{}, len(orders))
	for i, o := range orders {
		orderIDs[i] = o.ID
		userIDSet[o.UserID] = struct{}{}
		pointIDSet[o.PickupPointID] = struct{}{}
	}

	itemsByOrder, err := loadOrderItems(db, orderIDs)
	if err != nil {
		return nil, err
	}
	profilesByUser, err := loadUserProfiles(db, setKeys(userIDSet))
	if err != nil {
		return nil, err
	}
	pointsByID, err := loadPointNames(db, setKeys(pointIDSet))
	if err != nil {
		return nil, err
	}
	paymentsByOrder, err := loadPayments(db, orderIDs)
	if err != nil {
		return nil, err
	}
	refundTimeByOrder, err := loadLatestRefundTimes(db, orderIDs)
	if err != nil {
		return nil, err
	}
	verifyTimeByOrder, err := loadVerificationTimes(db, orderIDs)
	if err != nil {
		return nil, err
	}

	buf, err := buildOrderWorkbook(
		orders,
		itemsByOrder,
		profilesByUser,
		pointsByID,
		paymentsByOrder,
		refundTimeByOrder,
		verifyTimeByOrder,
		sc.crossPoint,
	)
	if err != nil {
		return nil, err
	}

	filename := fmt.Sprintf("order-exports-%s.xlsx", db.NowFunc().In(beijing).Format("20060102-150405"))
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	c.Header("Cache-Control", "no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, xlsxContentType, buf.Bytes())
	if c.Writer.Written() {
		return nil, nil
	}
	return nil, nil
}

func buildOrderWorkbook(
	orders []trade.Order,
	itemsByOrder map[uint64][]trade.Item,
	profilesByUser map[uint64]member.Profile,
	pointsByID map[uint64]string,
	paymentsByOrder map[uint64]trade.Payment,
	refundTimeByOrder map[uint64]time.Time,
	verifyTimeByOrder map[uint64]time.Time,
	includeChannelRef bool,
) (*bytes.Buffer, error) {
	f := excelize.NewFile()
	defer func() { _ = f.Close() }()

	defaultSheet := f.GetSheetName(0)
	if err := f.SetSheetName(defaultSheet, sheetDetail); err != nil {
		return nil, err
	}
	if _, err := f.NewSheet(sheetSummary); err != nil {
		return nil, err
	}

	if err := writeRow(f, sheetDetail, 1, toAnySlice(detailHeaders)); err != nil {
		return nil, err
	}
	if err := writeRow(f, sheetSummary, 1, toAnySlice(summaryHeaders)); err != nil {
		return nil, err
	}

	detailRow := 2
	summaryRow := 2

	for _, o := range orders {
		prof := profilesByUser[o.UserID]
		pointName := o.Snapshot.Point.Name
		if pointName == "" {
			pointName = pointsByID[o.PickupPointID]
		}

		paidAt := o.PaidAt
		txID := ""
		if p, ok := paymentsByOrder[o.ID]; ok {
			if p.SuccessTime != nil {
				paidAt = p.SuccessTime
			}
			if includeChannelRef && p.TransactionID != nil {
				txID = *p.TransactionID
			}
		}

		var verifyAt *time.Time
		if vt, ok := verifyTimeByOrder[o.ID]; ok && !vt.IsZero() {
			t := vt
			verifyAt = &t
		}
		var refundAt *time.Time
		if rt, ok := refundTimeByOrder[o.ID]; ok && !rt.IsZero() {
			t := rt
			refundAt = &t
		}

		orderNet := o.PaidCents - o.RefundedCents
		items := itemsByOrder[o.ID]

		var totalQty, totalRefundedQty, totalDeliveredQty, totalDueQty int64
		if len(items) == 0 {
			row := []any{
				o.OrderNo,
				o.GroupID,
				o.Snapshot.Title,
				o.PickupPointID,
				pointName,
				o.UserID,
				prof.Nickname,
				prof.Phone,
				o.Status,
				o.RefundStatus,
				formatBeijing(o.CreatedAt),
				formatBeijingPtr(paidAt),
				formatBeijingPtr(verifyAt),
				formatBeijingPtr(refundAt),
				txID,
				"",
				"",
				"",
				int64(0),
				int64(0),
				int64(0),
				int64(0),
				int64(0),
				int64(0),
				int64(0),
				o.OriginalCents,
				o.DiscountCents,
				o.PayableCents,
				o.PaidCents,
				o.RefundedCents,
				orderNet,
			}
			if err := writeRow(f, sheetDetail, detailRow, row); err != nil {
				return nil, err
			}
			detailRow++
		} else {
			for idx, it := range items {
				due := itemDueQty(o.Status, it)
				totalQty += it.Quantity
				totalRefundedQty += it.RefundedQty
				totalDeliveredQty += it.DeliveredQty
				totalDueQty += due

				// Order-level monetary totals are placed ONLY on the first item row
				// of each order so summing columns never double-counts multi-SKU orders.
				var origCol, discCol, payableCol, paidCol, refundedCol, netCol any
				if idx == 0 {
					origCol = o.OriginalCents
					discCol = o.DiscountCents
					payableCol = o.PayableCents
					paidCol = o.PaidCents
					refundedCol = o.RefundedCents
					netCol = orderNet
				} else {
					origCol = ""
					discCol = ""
					payableCol = ""
					paidCol = ""
					refundedCol = ""
					netCol = ""
				}

				row := []any{
					o.OrderNo,
					o.GroupID,
					o.Snapshot.Title,
					o.PickupPointID,
					pointName,
					o.UserID,
					prof.Nickname,
					prof.Phone,
					o.Status,
					o.RefundStatus,
					formatBeijing(o.CreatedAt),
					formatBeijingPtr(paidAt),
					formatBeijingPtr(verifyAt),
					formatBeijingPtr(refundAt),
					txID,
					it.SKUID,
					it.ProductName,
					it.Spec,
					it.Quantity,
					it.RefundedQty,
					it.DeliveredQty,
					due,
					it.PriceCents,
					it.DiscountCents,
					it.NetCents,
					origCol,
					discCol,
					payableCol,
					paidCol,
					refundedCol,
					netCol,
				}
				if err := writeRow(f, sheetDetail, detailRow, row); err != nil {
					return nil, err
				}
				detailRow++
			}
		}

		sumRow := []any{
			o.OrderNo,
			o.GroupID,
			o.Snapshot.Title,
			o.PickupPointID,
			pointName,
			o.UserID,
			prof.Nickname,
			prof.Phone,
			o.Status,
			o.RefundStatus,
			totalQty,
			totalRefundedQty,
			totalDeliveredQty,
			totalDueQty,
			o.OriginalCents,
			o.DiscountCents,
			o.PayableCents,
			o.PaidCents,
			o.RefundedCents,
			orderNet,
			formatBeijing(o.CreatedAt),
			formatBeijingPtr(paidAt),
			formatBeijingPtr(verifyAt),
		}
		if err := writeRow(f, sheetSummary, summaryRow, sumRow); err != nil {
			return nil, err
		}
		summaryRow++
	}

	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		return nil, err
	}
	return &buf, nil
}

func itemDueQty(orderStatus string, it trade.Item) int64 {
	if orderStatus != trade.Paid && orderStatus != trade.Ready {
		return 0
	}
	due := it.Quantity - it.RefundedQty - it.DeliveredQty
	if due < 0 {
		return 0
	}
	return due
}

func writeRow(f *excelize.File, sheet string, row int, values []any) error {
	cell, err := excelize.CoordinatesToCellName(1, row)
	if err != nil {
		return err
	}
	return f.SetSheetRow(sheet, cell, &values)
}

func toAnySlice(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func setKeys(m map[uint64]struct{}) []uint64 {
	out := make([]uint64, 0, len(m))
	for k := range m {
		if k != 0 {
			out = append(out, k)
		}
	}
	return out
}

func loadOrderItems(db *gorm.DB, orderIDs []uint64) (map[uint64][]trade.Item, error) {
	res := make(map[uint64][]trade.Item, len(orderIDs))
	if len(orderIDs) == 0 {
		return res, nil
	}
	var items []trade.Item
	if err := db.Where("order_id IN ?", orderIDs).Order("order_id ASC, sku_id ASC, id ASC").Find(&items).Error; err != nil {
		return nil, err
	}
	for _, it := range items {
		res[it.OrderID] = append(res[it.OrderID], it)
	}
	return res, nil
}

func loadUserProfiles(db *gorm.DB, userIDs []uint64) (map[uint64]member.Profile, error) {
	res := make(map[uint64]member.Profile, len(userIDs))
	if len(userIDs) == 0 {
		return res, nil
	}
	var users []member.User
	if err := db.Select("id, nickname, avatar_url, phone, is_leader").Where("id IN ?", userIDs).Find(&users).Error; err != nil {
		return nil, err
	}
	for _, u := range users {
		res[u.ID] = u.Profile()
	}
	return res, nil
}

func loadPointNames(db *gorm.DB, pointIDs []uint64) (map[uint64]string, error) {
	res := make(map[uint64]string, len(pointIDs))
	if len(pointIDs) == 0 {
		return res, nil
	}
	var points []pickup.Point
	if err := db.Select("id, name").Where("id IN ?", pointIDs).Find(&points).Error; err != nil {
		return nil, err
	}
	for _, p := range points {
		res[p.ID] = p.Name
	}
	return res, nil
}

func loadPayments(db *gorm.DB, orderIDs []uint64) (map[uint64]trade.Payment, error) {
	res := make(map[uint64]trade.Payment, len(orderIDs))
	if len(orderIDs) == 0 || !db.Migrator().HasTable("t_payment") {
		return res, nil
	}
	var rows []trade.Payment
	if err := db.Select("id, order_id, status, transaction_id, success_time").Where("order_id IN ?", orderIDs).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, p := range rows {
		res[p.OrderID] = p
	}
	return res, nil
}

func loadLatestRefundTimes(db *gorm.DB, orderIDs []uint64) (map[uint64]time.Time, error) {
	res := make(map[uint64]time.Time)
	if len(orderIDs) == 0 || !db.Migrator().HasTable("t_refund") {
		return res, nil
	}
	if !db.Migrator().HasColumn("t_refund", "order_id") || !db.Migrator().HasColumn("t_refund", "success_time") {
		return res, nil
	}
	var rows []struct {
		OrderID     uint64
		SuccessTime *time.Time
	}
	q := db.Table("t_refund").
		Select("order_id, success_time").
		Where("order_id IN ? AND success_time IS NOT NULL", orderIDs)
	if db.Migrator().HasColumn("t_refund", "status") {
		q = q.Where("status = ?", "success")
	}
	if err := q.Order("success_time ASC").Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.SuccessTime != nil {
			res[r.OrderID] = *r.SuccessTime
		}
	}
	return res, nil
}

func loadVerificationTimes(db *gorm.DB, orderIDs []uint64) (map[uint64]time.Time, error) {
	res := make(map[uint64]time.Time)
	if len(orderIDs) == 0 || !db.Migrator().HasTable("t_verification") {
		return res, nil
	}
	if !db.Migrator().HasColumn("t_verification", "success_order_id") {
		return res, nil
	}
	timeCol := verificationTimeColumn(db)
	if timeCol == "" {
		return res, nil
	}
	var rows []struct {
		SuccessOrderID uint64
		VerifiedAt     *time.Time
	}
	err := db.Table("t_verification").
		Select("success_order_id, "+timeCol+" AS verified_at").
		Where("success_order_id IN ?", orderIDs).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.VerifiedAt != nil {
			res[r.SuccessOrderID] = *r.VerifiedAt
		}
	}
	return res, nil
}

func verificationTimeColumn(db *gorm.DB) string {
	switch {
	case db.Migrator().HasColumn("t_verification", "verified_at"):
		return "verified_at"
	case db.Migrator().HasColumn("t_verification", "created_at"):
		return "created_at"
	default:
		return ""
	}
}

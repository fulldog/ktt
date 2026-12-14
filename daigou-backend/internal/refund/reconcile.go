package refund

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

func walkIDs(q *gorm.DB, visit func(uint64) error) error {
	var cursor uint64
	var first error
	for {
		var ids []uint64
		if err := q.Session(&gorm.Session{}).Where("id > ?", cursor).Order("id").Limit(100).Pluck("id", &ids).Error; err != nil {
			return errors.Join(first, err)
		}
		for _, id := range ids {
			if err := q.Statement.Context.Err(); err != nil {
				return errors.Join(first, err)
			}
			if err := visit(id); err != nil && first == nil {
				first = fmt.Errorf("refund task %d: %w", id, err)
			}
			cursor = id
		}
		if len(ids) < 100 {
			return first
		}
	}
}

// Tick consumes late-payment local messages, reconciles in-flight refunds with
// WeChat Pay, and imports yesterday's Beijing trade bill once available.
func Tick(ctx context.Context, db *gorm.DB, channel interface {
	wxpay.Refunds
	wxpay.TradeBills
}) error {
	db = db.WithContext(ctx)
	now := db.NowFunc().UTC()

	// 1. Consume trade.EventLatePayment outbox messages.
	lateMsgs := db.Model(&foundation.LocalMessage{}).
		Where("event_type = ? AND status IN ? AND next_run_at <= ?",
			trade.EventLatePayment, []string{foundation.MessagePending, foundation.MessageRunning}, now)
	lateErr := walkIDs(lateMsgs, func(id uint64) error {
		return consumeLatePayment(db, channel, id)
	})

	// 2. Poll processing refunds whose next_query_at is due.
	dueRefunds := db.Model(&Refund{}).
		Where("status = ? AND next_query_at <= ?", StatusProcessing, now)
	pollErr := walkIDs(dueRefunds, func(id uint64) error {
		return pollRefund(db, channel, id)
	})

	// 3. Auto-import yesterday's Beijing trade bill once past 10:00 CST.
	var billErr error
	bj := now.In(beijing)
	if available(channel) && bj.Hour() >= 10 {
		yesterday := bj.AddDate(0, 0, -1).Format(time.DateOnly)
		var count int64
		if err := db.Model(&Reconciliation{}).
			Where("business_date = ? AND channel = ?", yesterday, ChannelWeChat).
			Count(&count).Error; err != nil {
			billErr = err
		} else if count == 0 {
			_, err := Reconcile(ctx, db, channel, yesterday)
			if err != nil && !errors.Is(err, wxpay.ErrDisabled) {
				billErr = err
			}
		}
	}

	return errors.Join(lateErr, pollErr, billErr)
}

func consumeLatePayment(db *gorm.DB, channel wxpay.Refunds, msgID uint64) error {
	var msg foundation.LocalMessage
	if err := db.Take(&msg, msgID).Error; err != nil {
		return err
	}
	if msg.EventType != trade.EventLatePayment || msg.Status == foundation.MessageDone {
		return nil
	}
	var pRef trade.Payment
	if err := db.Where("out_trade_no = ?", msg.BusinessRef).Take(&pRef).Error; err != nil {
		return err
	}

	var refundID uint64
	err := db.Transaction(func(tx *gorm.DB) error {
		_, o, _, err := trade.LockOrder(tx, pRef.OrderID)
		if err != nil {
			return err
		}
		var p trade.Payment
		if err := tx.Clauses(writeLock).Take(&p, pRef.ID).Error; err != nil {
			return err
		}
		var m foundation.LocalMessage
		if err := tx.Clauses(writeLock).Take(&m, msgID).Error; err != nil {
			return err
		}
		if m.Status == foundation.MessageDone {
			return nil
		}
		if p.Status != trade.PaymentSuccess || !p.Late || o.Status != trade.Cancelled {
			return catalog.ErrConflict
		}
		if _, err := p.ChannelPayment(); err != nil {
			return err
		}

		rno := fmt.Sprintf("LATE%d", p.ID)
		var existing Refund
		res := tx.Clauses(writeLock).Where("refund_no = ?", rno).Limit(1).Find(&existing)
		if res.Error != nil {
			return res.Error
		}
		now := tx.NowFunc().UTC().Truncate(time.Millisecond)
		if res.RowsAffected > 0 {
			refundID = existing.ID
			if existing.Status == StatusSuccess {
				return tx.Model(&m).Updates(map[string]any{"status": foundation.MessageDone, "last_error": ""}).Error
			}
			return tx.Model(&m).Updates(map[string]any{
				"status":      foundation.MessageRunning,
				"attempts":    m.Attempts + 1,
				"next_run_at": now.Add(time.Minute),
			}).Error
		}

		r := Refund{
			RefundNo:      rno,
			OrderID:       o.ID,
			PaymentID:     p.ID,
			GroupID:       o.GroupID,
			PickupPointID: o.PickupPointID,
			UserID:        o.UserID,
			Initiator:     "system",
			InitiatorID:   0,
			Kind:          KindLate,
			Status:        StatusProcessing,
			AmountCents:   p.AmountCents,
			Reason:        "晚到款全额原路退",
			NextQueryAt:   now,
		}
		if err := tx.Create(&r).Error; err != nil {
			return err
		}
		refundID = r.ID
		if err := tx.Model(&m).Updates(map[string]any{
			"status":      foundation.MessageRunning,
			"attempts":    m.Attempts + 1,
			"next_run_at": now.Add(time.Minute),
		}).Error; err != nil {
			return err
		}
		return writeAudit(tx, "system", 0, "refund", r.ID, "refund.late_create",
			trade.RefundLate, fmt.Sprintf("refund_no=%s amount=%d", r.RefundNo, r.AmountCents),
			"晚到款全额原路退", "refund.tick")
	})
	if err != nil || refundID == 0 {
		return err
	}
	return pollRefund(db, channel, refundID)
}

func pollRefund(db *gorm.DB, channel wxpay.Refunds, refundID uint64) error {
	var r Refund
	var wxReq wxpay.RefundRequest
	var lease time.Time

	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(writeLock).Take(&r, refundID).Error; err != nil {
			return err
		}
		now := tx.NowFunc().UTC().Truncate(time.Millisecond)
		if r.Status != StatusProcessing || now.Before(r.NextQueryAt) {
			r.ID = 0
			return nil
		}
		var p trade.Payment
		if err := tx.Clauses(readLock).Take(&p, r.PaymentID).Error; err != nil {
			return err
		}
		cp, err := p.ChannelPayment()
		if err != nil {
			return err
		}
		lease = now.Add(90 * time.Second)
		if err := one(tx.Model(&r).Where("status = ?", StatusProcessing).Update("next_query_at", lease)); err != nil {
			return err
		}
		wxReq = buildWXRequest(cp, r)
		return nil
	})
	if err != nil || r.ID == 0 {
		return err
	}

	if !available(channel) {
		return releasePollLease(db, r.ID, lease, endpoint.ErrUnavailable)
	}
	ctx := db.Statement.Context
	var res wxpay.Refund
	if !r.Submitted && r.ChannelRefundID == nil {
		// Try querying first in case a previous outbound request succeeded before timeout;
		// if not found on channel yet, submit with the exact same OutRefundNo.
		if qRes, qErr := channel.QueryRefund(ctx, wxReq); qErr == nil {
			res = qRes
		} else {
			res, err = channel.Refund(ctx, wxReq)
			if err != nil {
				return releasePollLease(db, r.ID, lease, endpoint.ErrUnavailable)
			}
		}
	} else {
		res, err = channel.QueryRefund(ctx, wxReq)
		if err != nil {
			return releasePollLease(db, r.ID, lease, endpoint.ErrUnavailable)
		}
	}
	if err := applyChannelResult(db, res, "refund.tick"); err != nil {
		return releasePollLease(db, r.ID, lease, err)
	}
	return nil
}

func releasePollLease(db *gorm.DB, refundID uint64, lease time.Time, cause error) error {
	upd := db.Model(&Refund{}).
		Where("id = ? AND status = ? AND next_query_at = ?", refundID, StatusProcessing, lease).
		Updates(map[string]any{
			"query_failures": gorm.Expr("query_failures + 1"),
			"next_query_at":  db.NowFunc().UTC().Add(time.Minute),
		})
	return errors.Join(cause, upd.Error)
}

type billEntry struct {
	EventType   string
	BizNo       string
	ChannelNo   string
	AmountCents int64
	Status      string
}

func parseYuanCents(raw string) (int64, error) {
	s := strings.TrimSpace(strings.TrimPrefix(raw, "`"))
	if s == "" {
		return 0, nil
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, catalog.ErrInvalid
	}
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole < 0 {
		return 0, catalog.ErrInvalid
	}
	var frac int64
	if len(parts) == 2 {
		f := parts[1]
		switch len(f) {
		case 0:
		case 1:
			f += "0"
		case 2:
		default:
			return 0, catalog.ErrInvalid
		}
		if f != "" {
			frac, err = strconv.ParseInt(f, 10, 64)
			if err != nil || frac < 0 {
				return 0, catalog.ErrInvalid
			}
		}
	}
	cents := whole*100 + frac
	if neg {
		cents = -cents
	}
	return cents, nil
}

func cleanCell(s string) string {
	s = strings.TrimPrefix(s, "\xef\xbb\xbf")
	s = strings.TrimSpace(s)
	return strings.TrimPrefix(s, "`")
}

func parseTradeBill(data []byte) ([]billEntry, error) {
	trimmed := bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	r := csv.NewReader(bytes.NewReader(trimmed))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	header, err := r.Read()
	if err != nil {
		return nil, wxpay.ErrBill
	}
	col := make(map[string]int, len(header))
	for i, h := range header {
		col[cleanCell(h)] = i
	}
	get := func(row []string, names ...string) string {
		for _, name := range names {
			if idx, ok := col[name]; ok && idx < len(row) {
				return cleanCell(row[idx])
			}
		}
		return ""
	}

	var entries []billEntry
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, wxpay.ErrBill
		}
		if len(row) == 0 {
			continue
		}
		first := cleanCell(row[0])
		if first == "" || strings.HasPrefix(first, "总交易单数") {
			break
		}
		tradeStatus := get(row, "交易状态")
		outTradeNo := get(row, "商户订单号")
		txID := get(row, "微信订单号")
		outRefundNo := get(row, "商户退款单号")
		chRefundID := get(row, "微信退款单号")
		refundStatus := get(row, "退款状态")

		if tradeStatus == "REFUND" || (outRefundNo != "" && outRefundNo != "0") {
			amtStr := get(row, "退款金额", "申请退款金额")
			cents, err := parseYuanCents(amtStr)
			if err != nil {
				return nil, wxpay.ErrBill
			}
			if refundStatus == "" {
				refundStatus = "SUCCESS"
			}
			entries = append(entries, billEntry{
				EventType:   EventRefund,
				BizNo:       outRefundNo,
				ChannelNo:   chRefundID,
				AmountCents: cents,
				Status:      refundStatus,
			})
			continue
		}
		if tradeStatus == "SUCCESS" || (outTradeNo != "" && tradeStatus == "") {
			amtStr := get(row, "订单金额", "应结订单金额", "总金额")
			cents, err := parseYuanCents(amtStr)
			if err != nil {
				return nil, wxpay.ErrBill
			}
			entries = append(entries, billEntry{
				EventType:   EventPayment,
				BizNo:       outTradeNo,
				ChannelNo:   txID,
				AmountCents: cents,
				Status:      "SUCCESS",
			})
		}
	}
	return entries, nil
}

// Reconcile downloads the verified WeChat ALL trade bill for the Beijing
// business date (YYYY-MM-DD) and reconciles it idempotently against local
// payments and refunds attributed by their respective SuccessTime.
func Reconcile(ctx context.Context, db *gorm.DB, bills wxpay.TradeBills, businessDate string) (Reconciliation, error) {
	var out Reconciliation
	day, err := time.ParseInLocation(time.DateOnly, businessDate, beijing)
	if err != nil {
		return out, catalog.ErrInvalid
	}
	if !available(bills) {
		return out, endpoint.ErrUnavailable
	}
	bill, err := bills.DownloadTradeBill(ctx, businessDate)
	if err != nil {
		return out, err
	}
	entries, err := parseTradeBill(bill.Data)
	if err != nil {
		return out, err
	}

	dayStart := day.UTC()
	dayEnd := day.AddDate(0, 0, 1).UTC()

	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialize repeated imports for the same (business_date, channel).
		var existing Reconciliation
		res := tx.Clauses(writeLock).Where("business_date = ? AND channel = ?", businessDate, ChannelWeChat).Limit(1).Find(&existing)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 && existing.BillHashType == bill.HashType && existing.BillHashValue == bill.HashValue {
			out = existing
			out.present()
			return nil
		}

		// Local payments settled on this Beijing business day (by SuccessTime).
		var localPays []trade.Payment
		if err := tx.Clauses(readLock).
			Where("status = ? AND success_time >= ? AND success_time < ?", trade.PaymentSuccess, dayStart, dayEnd).
			Order("id").Find(&localPays).Error; err != nil {
			return err
		}
		// Local refunds settled on this Beijing business day (by SuccessTime).
		var localRefunds []Refund
		if err := tx.Clauses(readLock).
			Where("status = ? AND success_time >= ? AND success_time < ?", StatusSuccess, dayStart, dayEnd).
			Order("id").Find(&localRefunds).Error; err != nil {
			return err
		}

		payByNo := make(map[string]trade.Payment, len(localPays))
		var localPayCents int64
		for _, p := range localPays {
			payByNo[p.OutTradeNo] = p
			localPayCents += p.AmountCents
		}
		refByNo := make(map[string]Refund, len(localRefunds))
		var localRefCents int64
		for _, r := range localRefunds {
			refByNo[r.RefundNo] = r
			localRefCents += r.AmountCents
		}

		chPaySeen := make(map[string]bool)
		chRefSeen := make(map[string]bool)
		var chPayCount, chPayCents, chRefCount, chRefCents int64
		var diffs []ReconciliationDetail

		for _, e := range entries {
			if e.EventType == EventPayment {
				chPayCount++
				chPayCents += e.AmountCents
				chPaySeen[e.BizNo] = true
				lp, ok := payByNo[e.BizNo]
				if !ok {
					// Check if it exists locally outside this business day or still pending.
					var anyPay trade.Payment
					found := tx.Clauses(readLock).Where("out_trade_no = ?", e.BizNo).Limit(1).Find(&anyPay)
					if found.Error != nil {
						return found.Error
					}
					if found.RowsAffected > 0 {
						diffs = append(diffs, ReconciliationDetail{
							EventType:          EventPayment,
							BizNo:              e.BizNo,
							ChannelNo:          e.ChannelNo,
							DiffType:           DiffCrossDayProcessing,
							LocalAmountCents:   anyPay.AmountCents,
							ChannelAmountCents: e.AmountCents,
							LocalStatus:        anyPay.Status,
							ChannelStatus:      e.Status,
							OrderID:            anyPay.OrderID,
							Status:             DiffOpen,
						})
					} else {
						diffs = append(diffs, ReconciliationDetail{
							EventType:          EventPayment,
							BizNo:              e.BizNo,
							ChannelNo:          e.ChannelNo,
							DiffType:           DiffChannelOnly,
							ChannelAmountCents: e.AmountCents,
							ChannelStatus:      e.Status,
							Status:             DiffOpen,
						})
					}
					continue
				}
				txID := ""
				if lp.TransactionID != nil {
					txID = *lp.TransactionID
				}
				if lp.AmountCents != e.AmountCents || (e.ChannelNo != "" && txID != e.ChannelNo) {
					diffs = append(diffs, ReconciliationDetail{
						EventType:          EventPayment,
						BizNo:              e.BizNo,
						ChannelNo:          e.ChannelNo,
						DiffType:           DiffAmountMismatch,
						LocalAmountCents:   lp.AmountCents,
						ChannelAmountCents: e.AmountCents,
						LocalStatus:        lp.Status,
						ChannelStatus:      e.Status,
						OrderID:            lp.OrderID,
						Status:             DiffOpen,
					})
				}
				continue
			}

			// EventRefund
			if e.Status == "SUCCESS" {
				chRefCount++
				chRefCents += e.AmountCents
			}
			chRefSeen[e.BizNo] = true
			lr, ok := refByNo[e.BizNo]
			if !ok {
				var anyRef Refund
				found := tx.Clauses(readLock).Where("refund_no = ?", e.BizNo).Limit(1).Find(&anyRef)
				if found.Error != nil {
					return found.Error
				}
				if found.RowsAffected > 0 {
					diffs = append(diffs, ReconciliationDetail{
						EventType:          EventRefund,
						BizNo:              e.BizNo,
						ChannelNo:          e.ChannelNo,
						DiffType:           DiffCrossDayProcessing,
						LocalAmountCents:   anyRef.AmountCents,
						ChannelAmountCents: e.AmountCents,
						LocalStatus:        anyRef.Status,
						ChannelStatus:      e.Status,
						OrderID:            anyRef.OrderID,
						Status:             DiffOpen,
					})
				} else {
					diffType := DiffChannelOnly
					if e.Status != "SUCCESS" {
						diffType = DiffCrossDayProcessing
					}
					diffs = append(diffs, ReconciliationDetail{
						EventType:          EventRefund,
						BizNo:              e.BizNo,
						ChannelNo:          e.ChannelNo,
						DiffType:           diffType,
						ChannelAmountCents: e.AmountCents,
						ChannelStatus:      e.Status,
						Status:             DiffOpen,
					})
				}
				continue
			}
			if e.Status != "SUCCESS" {
				diffs = append(diffs, ReconciliationDetail{
					EventType:          EventRefund,
					BizNo:              e.BizNo,
					ChannelNo:          e.ChannelNo,
					DiffType:           DiffCrossDayProcessing,
					LocalAmountCents:   lr.AmountCents,
					ChannelAmountCents: e.AmountCents,
					LocalStatus:        lr.Status,
					ChannelStatus:      e.Status,
					OrderID:            lr.OrderID,
					Status:             DiffOpen,
				})
				continue
			}
			chID := ""
			if lr.ChannelRefundID != nil {
				chID = *lr.ChannelRefundID
			}
			if lr.AmountCents != e.AmountCents || (e.ChannelNo != "" && chID != e.ChannelNo) {
				diffs = append(diffs, ReconciliationDetail{
					EventType:          EventRefund,
					BizNo:              e.BizNo,
					ChannelNo:          e.ChannelNo,
					DiffType:           DiffAmountMismatch,
					LocalAmountCents:   lr.AmountCents,
					ChannelAmountCents: e.AmountCents,
					LocalStatus:        lr.Status,
					ChannelStatus:      e.Status,
					OrderID:            lr.OrderID,
					Status:             DiffOpen,
				})
			}
		}

		// Local-only payments and refunds settled on businessDate but missing from channel bill.
		for _, lp := range localPays {
			if !chPaySeen[lp.OutTradeNo] {
				txID := ""
				if lp.TransactionID != nil {
					txID = *lp.TransactionID
				}
				diffs = append(diffs, ReconciliationDetail{
					EventType:        EventPayment,
					BizNo:            lp.OutTradeNo,
					ChannelNo:        txID,
					DiffType:         DiffLocalOnly,
					LocalAmountCents: lp.AmountCents,
					LocalStatus:      lp.Status,
					OrderID:          lp.OrderID,
					Status:           DiffOpen,
				})
			}
		}
		for _, lr := range localRefunds {
			if !chRefSeen[lr.RefundNo] {
				chID := ""
				if lr.ChannelRefundID != nil {
					chID = *lr.ChannelRefundID
				}
				diffs = append(diffs, ReconciliationDetail{
					EventType:        EventRefund,
					BizNo:            lr.RefundNo,
					ChannelNo:        chID,
					DiffType:         DiffLocalOnly,
					LocalAmountCents: lr.AmountCents,
					LocalStatus:      lr.Status,
					OrderID:          lr.OrderID,
					Status:           DiffOpen,
				})
			}
		}

		// Local refunds created on or before dayEnd that are still processing/abnormal.
		var inFlight []Refund
		if err := tx.Clauses(readLock).
			Where("status IN ? AND created_at < ?", []string{StatusProcessing, StatusAbnormal}, dayEnd).
			Order("id").Find(&inFlight).Error; err != nil {
			return err
		}
		for _, r := range inFlight {
			if chRefSeen[r.RefundNo] {
				continue
			}
			chID := ""
			if r.ChannelRefundID != nil {
				chID = *r.ChannelRefundID
			}
			diffs = append(diffs, ReconciliationDetail{
				EventType:        EventRefund,
				BizNo:            r.RefundNo,
				ChannelNo:        chID,
				DiffType:         DiffCrossDayProcessing,
				LocalAmountCents: r.AmountCents,
				LocalStatus:      r.Status,
				OrderID:          r.OrderID,
				Status:           DiffOpen,
			})
		}

		status := ReconBalanced
		if len(diffs) > 0 {
			status = ReconMismatch
		}
		rec := Reconciliation{
			BusinessDate:       businessDate,
			Channel:            ChannelWeChat,
			BillHashType:       bill.HashType,
			BillHashValue:      bill.HashValue,
			Version:            1,
			Status:             status,
			LocalPayCount:      int64(len(localPays)),
			LocalPayCents:      localPayCents,
			ChannelPayCount:    chPayCount,
			ChannelPayCents:    chPayCents,
			LocalRefundCount:   int64(len(localRefunds)),
			LocalRefundCents:   localRefCents,
			ChannelRefundCount: chRefCount,
			ChannelRefundCents: chRefCents,
			LocalNetCents:      localPayCents - localRefCents,
			ChannelNetCents:    chPayCents - chRefCents,
			DiffCount:          int64(len(diffs)),
			OpenDiffCount:      int64(len(diffs)),
		}
		if existing.ID == 0 {
			if err := tx.Create(&rec).Error; err != nil {
				return err
			}
		} else {
			rec.ID = existing.ID
			rec.Version = existing.Version + 1
			rec.CreatedAt = existing.CreatedAt
			if err := tx.Model(&existing).Updates(map[string]any{
				"bill_hash_type":       rec.BillHashType,
				"bill_hash_value":      rec.BillHashValue,
				"version":              rec.Version,
				"status":               rec.Status,
				"local_pay_count":      rec.LocalPayCount,
				"local_pay_cents":      rec.LocalPayCents,
				"channel_pay_count":    rec.ChannelPayCount,
				"channel_pay_cents":    rec.ChannelPayCents,
				"local_refund_count":   rec.LocalRefundCount,
				"local_refund_cents":   rec.LocalRefundCents,
				"channel_refund_count": rec.ChannelRefundCount,
				"channel_refund_cents": rec.ChannelRefundCents,
				"local_net_cents":      rec.LocalNetCents,
				"channel_net_cents":    rec.ChannelNetCents,
				"diff_count":           rec.DiffCount,
				"open_diff_count":      rec.OpenDiffCount,
			}).Error; err != nil {
				return err
			}
		}

		for i := range diffs {
			diffs[i].ReconciliationID = rec.ID
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "reconciliation_id"}, {Name: "event_type"}, {Name: "biz_no"}},
				DoUpdates: clause.AssignmentColumns([]string{
					"channel_no", "diff_type", "local_amount_cents", "channel_amount_cents",
					"local_status", "channel_status", "order_id",
				}),
			}).Create(&diffs[i]).Error; err != nil {
				return err
			}
		}

		if existing.ID != 0 {
			var openCount int64
			if err := tx.Model(&ReconciliationDetail{}).
				Where("reconciliation_id = ? AND status <> ?", rec.ID, DiffResolved).
				Count(&openCount).Error; err != nil {
				return err
			}
			rec.OpenDiffCount = openCount
			if openCount == 0 {
				if rec.DiffCount == 0 {
					rec.Status = ReconBalanced
				} else {
					rec.Status = ReconResolved
				}
			} else {
				rec.Status = ReconMismatch
			}
			if err := tx.Model(&rec).Updates(map[string]any{
				"open_diff_count": rec.OpenDiffCount,
				"status":          rec.Status,
			}).Error; err != nil {
				return err
			}
		}

		if err := writeAudit(tx, "system", 0, "reconciliation", rec.ID, "reconciliation.import",
			"", fmt.Sprintf("date=%s version=%d status=%s diffs=%d", rec.BusinessDate, rec.Version, rec.Status, rec.DiffCount),
			"", "refund.reconcile"); err != nil {
			return err
		}
		rec.present()
		out = rec
		return nil
	})
	return out, err
}

// @Summary A58 查询日结汇总
// @Tags 后台日结
// @Security AdminBearer
// @Param business_date query string false "业务日 YYYY-MM-DD（北京时间）"
// @Param from_date query string false "起始业务日（含）"
// @Param to_date query string false "截止业务日（含）"
// @Param channel query string false "渠道（wechat）"
// @Param status query string false "balanced|mismatch|resolved"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Reconciliation}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/reconciliations [get]
func listReconciliations(c *gin.Context, db *gorm.DB) (any, error) {
	if _, err := requireCrossPointFinance(c, db); err != nil {
		return nil, err
	}
	q := db.Model(&Reconciliation{})
	if d := c.Query("business_date"); d != "" {
		if _, err := time.Parse(time.DateOnly, d); err != nil {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("business_date = ?", d)
	}
	if d := c.Query("from_date"); d != "" {
		if _, err := time.Parse(time.DateOnly, d); err != nil {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("business_date >= ?", d)
	}
	if d := c.Query("to_date"); d != "" {
		if _, err := time.Parse(time.DateOnly, d); err != nil {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("business_date <= ?", d)
	}
	if ch := c.Query("channel"); ch != "" {
		q = q.Where("channel = ?", ch)
	}
	switch s := c.Query("status"); s {
	case "":
	case ReconBalanced, ReconMismatch, ReconResolved:
		q = q.Where("status = ?", s)
	default:
		return nil, catalog.ErrInvalid
	}
	var rows []Reconciliation
	page, err := catalog.Paginate(c, q.Order("business_date DESC"), &rows)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].present()
	}
	return page, nil
}

// @Summary A121 查询逐笔对账差异
// @Tags 后台日结
// @Security AdminBearer
// @Param id path int true "日结 ID"
// @Param event_type query string false "payment|refund"
// @Param diff_type query string false "channel_only|local_only|amount_mismatch|cross_day_processing"
// @Param status query string false "open|in_progress|resolved"
// @Param assignee_id query int false "责任人管理员 ID"
// @Param biz_no query string false "商户单号或退款号"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]ReconciliationDetail}}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/reconciliations/{id}/differences [get]
func listDifferences(c *gin.Context, db *gorm.DB) (any, error) {
	if _, err := requireCrossPointFinance(c, db); err != nil {
		return nil, err
	}
	recID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var exists Reconciliation
	if err := db.Select("id").Take(&exists, recID).Error; err != nil {
		return nil, err
	}
	q := db.Model(&ReconciliationDetail{}).Where("reconciliation_id = ?", recID)
	switch et := c.Query("event_type"); et {
	case "":
	case EventPayment, EventRefund:
		q = q.Where("event_type = ?", et)
	default:
		return nil, catalog.ErrInvalid
	}
	switch dt := c.Query("diff_type"); dt {
	case "":
	case DiffChannelOnly, DiffLocalOnly, DiffAmountMismatch, DiffCrossDayProcessing:
		q = q.Where("diff_type = ?", dt)
	default:
		return nil, catalog.ErrInvalid
	}
	switch s := c.Query("status"); s {
	case "":
	case DiffOpen, DiffInProgress, DiffResolved:
		q = q.Where("status = ?", s)
	default:
		return nil, catalog.ErrInvalid
	}
	q, err = filterUint64(c, q, "assignee_id")
	if err != nil {
		return nil, err
	}
	if biz := c.Query("biz_no"); biz != "" {
		q = q.Where("biz_no = ?", biz)
	}
	var rows []ReconciliationDetail
	page, err := catalog.Paginate(c, q.Order("id ASC"), &rows)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].present()
	}
	return page, nil
}

type UpdateDifferenceRequest struct {
	AssigneeID *uint64    `json:"assignee_id"`
	DueAt      *time.Time `json:"due_at"`
	Evidence   *string    `json:"evidence"`
	Status     *string    `json:"status"`
	ReviewNote *string    `json:"review_note"`
}

// @Summary A122 分派对账差异、记录证据并复核结案（不修改原流水）
// @Tags 后台日结
// @Security AdminBearer
// @Accept json
// @Param id path int true "对账差异 ID"
// @Param body body UpdateDifferenceRequest true "分派与复核信息"
// @Success 200 {object} catalog.Response{data=ReconciliationDetail}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/reconciliation-differences/{id} [patch]
func updateDifference(c *gin.Context, db *gorm.DB) (any, error) {
	adm, err := requireCrossPointFinance(c, db)
	if err != nil {
		return nil, err
	}
	diffID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var in UpdateDifferenceRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	if in.AssigneeID == nil && in.DueAt == nil && in.Evidence == nil && in.Status == nil && in.ReviewNote == nil {
		return nil, catalog.ErrInvalid
	}
	if in.Evidence != nil {
		*in.Evidence = strings.TrimSpace(*in.Evidence)
		if utf8.RuneCountInString(*in.Evidence) > 1024 {
			return nil, catalog.ErrInvalid
		}
	}
	if in.ReviewNote != nil {
		*in.ReviewNote = strings.TrimSpace(*in.ReviewNote)
		if utf8.RuneCountInString(*in.ReviewNote) > 512 {
			return nil, catalog.ErrInvalid
		}
	}
	if in.Status != nil {
		switch *in.Status {
		case DiffOpen, DiffInProgress, DiffResolved:
		default:
			return nil, catalog.ErrInvalid
		}
	}

	var out ReconciliationDetail
	tr := traceID(c)
	err = db.Transaction(func(tx *gorm.DB) error {
		var ref ReconciliationDetail
		if err := tx.Select("id, reconciliation_id").Take(&ref, diffID).Error; err != nil {
			return err
		}
		var rec Reconciliation
		if err := tx.Clauses(writeLock).Take(&rec, ref.ReconciliationID).Error; err != nil {
			return err
		}
		var d ReconciliationDetail
		if err := tx.Clauses(writeLock).Take(&d, diffID).Error; err != nil {
			return err
		}

		before := fmt.Sprintf("status=%s assignee=%d", d.Status, d.AssigneeID)
		updates := map[string]any{}
		if in.AssigneeID != nil {
			if *in.AssigneeID > 0 {
				var cnt int64
				if err := tx.Table("t_admin").Where("id = ? AND enabled = ?", *in.AssigneeID, true).Count(&cnt).Error; err != nil {
					return err
				}
				if cnt != 1 {
					return catalog.ErrInvalid
				}
			}
			d.AssigneeID = *in.AssigneeID
			updates["assignee_id"] = d.AssigneeID
		}
		if in.DueAt != nil {
			t := in.DueAt.UTC().Truncate(time.Millisecond)
			d.DueAt = &t
			updates["due_at"] = d.DueAt
		}
		if in.Evidence != nil {
			d.Evidence = *in.Evidence
			updates["evidence"] = d.Evidence
		}
		if in.ReviewNote != nil {
			d.ReviewNote = *in.ReviewNote
			updates["review_note"] = d.ReviewNote
		}
		if in.Status != nil {
			if *in.Status == DiffResolved {
				if d.Evidence == "" || d.ReviewNote == "" {
					return catalog.ErrInvalid
				}
				now := tx.NowFunc().UTC().Truncate(time.Millisecond)
				d.ReviewerID = adm.ID
				d.ReviewedAt = &now
				updates["reviewer_id"] = d.ReviewerID
				updates["reviewed_at"] = d.ReviewedAt
			}
			d.Status = *in.Status
			updates["status"] = d.Status
		}
		if err := one(tx.Model(&d).Updates(updates)); err != nil {
			return err
		}

		var openCount int64
		if err := tx.Model(&ReconciliationDetail{}).
			Where("reconciliation_id = ? AND status <> ?", rec.ID, DiffResolved).
			Count(&openCount).Error; err != nil {
			return err
		}
		recStatus := ReconMismatch
		if openCount == 0 {
			if rec.DiffCount == 0 {
				recStatus = ReconBalanced
			} else {
				recStatus = ReconResolved
			}
		}
		if err := one(tx.Model(&rec).Updates(map[string]any{
			"open_diff_count": openCount,
			"status":          recStatus,
		})); err != nil {
			return err
		}
		if err := writeAudit(tx, "admin", adm.ID, "reconciliation_detail", d.ID, "reconciliation.difference_update",
			before, fmt.Sprintf("status=%s assignee=%d open_diffs=%d", d.Status, d.AssigneeID, openCount),
			d.ReviewNote, tr); err != nil {
			return err
		}
		d.present()
		out = d
		return nil
	})
	return out, err
}

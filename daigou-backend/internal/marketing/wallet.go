package marketing

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
)

func number(prefix string) (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf[:]), nil
}

// The caller locks the user first. Serializing on the template also protects
// the very first claim, when there is no wallet row to lock yet.
func issue(tx *gorm.DB, userID, couponID uint64, source string) (UserCoupon, error) {
	var c Coupon
	var item UserCoupon
	if err := current(tx, true).Take(&c, couponID).Error; err != nil {
		return item, err
	}
	if !c.Enabled || c.Source != source || !c.active(tx.NowFunc()) || c.Issued >= c.Total {
		return item, catalog.ErrConflict
	}
	var ids []uint64
	if err := current(tx, true).Model(&UserCoupon{}).Where("user_id = ? AND coupon_id = ?", userID, couponID).
		Limit(int(c.PerUser)).Pluck("id", &ids).Error; err != nil {
		return item, err
	}
	if int64(len(ids)) >= c.PerUser {
		return item, catalog.ErrConflict
	}
	if err := one(tx.Model(&c).Where("issued < total AND ends_at > ?", tx.NowFunc().UTC()).
		Update("issued", gorm.Expr("issued + 1"))); err != nil {
		return item, err
	}
	no, err := number("CP")
	if err != nil {
		return item, err
	}
	item = UserCoupon{Terms: c.Terms, IssueNo: no, UserID: userID, CouponID: c.ID, Name: c.Name, Version: c.Version,
		Source: source, Status: Available, ExpiresAt: c.EndsAt}
	err = tx.Create(&item).Error
	return item, err
}

// spend consumes expiring lots first; opening balances without a lot are last.
func spend(tx *gorm.DB, u *member.User, cost int64) error {
	if cost <= 0 || u.Points < cost {
		return catalog.ErrConflict
	}
	var lots []PointsRecord
	if err := current(tx, true).Where("user_id = ? AND asset_type = ? AND remaining > 0", u.ID, points).
		Order("expires_at IS NULL, expires_at, id").Find(&lots).Error; err != nil {
		return err
	}
	left := cost
	for _, l := range lots {
		if left == 0 {
			break
		}
		n := min(l.Remaining, left)
		if err := one(tx.Model(&l).Where("remaining >= ?", n).Update("remaining", gorm.Expr("remaining - ?", n))); err != nil {
			return err
		}
		left -= n
	}
	return one(tx.Model(u).Where("points >= ?", cost).Update("points", gorm.Expr("points - ?", cost)))
}

func redeem(tx *gorm.DB, u *member.User, goodsID uint64) (PointsExchange, error) {
	var out PointsExchange
	var g PointsGoods
	if err := current(tx, true).Take(&g, goodsID).Error; err != nil {
		return out, err
	}
	if !g.Enabled {
		return out, catalog.ErrConflict
	}
	if err := expireLots(tx, u, tx.NowFunc().UTC()); err != nil {
		return out, err
	}
	if err := spend(tx, u, g.Cost); err != nil {
		return out, err
	}
	c, err := issue(tx, u.ID, g.CouponID, Exchange)
	if err != nil {
		return out, err
	}
	no, err := number("EX")
	if err != nil {
		return out, err
	}
	record := PointsRecord{UserID: u.ID, AssetType: points, EventNo: no, Kind: Exchange, Delta: -g.Cost}
	if err := tx.Create(&record).Error; err != nil {
		return out, err
	}
	out = PointsExchange{ExchangeNo: no, UserID: u.ID, GoodsID: g.ID, Cost: g.Cost, RecordID: record.ID, UserCouponID: c.ID}
	err = tx.Create(&out).Error
	return out, err
}

func expireLots(tx *gorm.DB, u *member.User, now time.Time) error {
	var lots []PointsRecord
	if err := current(tx, true).Where("user_id = ? AND asset_type = ? AND remaining > 0 AND expires_at <= ?", u.ID, points, now).
		Order("id").Find(&lots).Error; err != nil {
		return err
	}
	for _, l := range lots {
		if u.Points < l.Remaining {
			return catalog.ErrConflict
		}
		r := PointsRecord{UserID: u.ID, AssetType: points, Kind: Expired, OrderID: l.OrderID, EventNo: fmt.Sprintf("expiry:%d", l.ID), Delta: -l.Remaining}
		if err := tx.Create(&r).Error; err != nil {
			return err
		}
		if err := one(tx.Model(&l).Where("remaining = ?", l.Remaining).Update("remaining", 0)); err != nil {
			return err
		}
		u.Points += r.Delta
	}
	if len(lots) > 0 {
		return one(tx.Model(u).Update("points", u.Points))
	}
	return nil
}

const reminderLead = 24 * time.Hour

// Tick processes expired balances and coupons. An order hold is released only
// by Release, never by wall clock alone (payment may be in flight).
func Tick(ctx context.Context, db *gorm.DB) error {
	db = db.WithContext(ctx)
	now := db.NowFunc().UTC()
	if err := db.Model(&UserCoupon{}).Where("status = ? AND expires_at <= ?", Available, now).Update("status", Expired).Error; err != nil {
		return err
	}
	var users []uint64
	if err := db.Model(&PointsRecord{}).Distinct("user_id").Where("asset_type = ? AND remaining > 0 AND expires_at <= ?", points, now).
		Order("user_id").Pluck("user_id", &users).Error; err != nil {
		return err
	}
	for _, uid := range users {
		if err := db.Transaction(func(tx *gorm.DB) error {
			u, err := lockUser(tx, uid, false)
			if err != nil {
				return err
			}
			return expireLots(tx, &u, now)
		}); err != nil {
			return err
		}
	}
	var ids []uint64
	if err := db.Model(&UserCoupon{}).Where("status = ? AND reminded_at IS NULL AND expires_at > ? AND expires_at <= ?", Available, now, now.Add(reminderLead)).
		Order("id").Pluck("id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		if err := db.Transaction(func(tx *gorm.DB) error {
			// Claim and enqueue commit together. An outbox failure must leave
			// the coupon eligible for the next run, including on SQLite.
			at := tx.NowFunc().UTC()
			claim := tx.Model(&UserCoupon{}).
				Where("id = ? AND status = ? AND reminded_at IS NULL AND expires_at > ? AND expires_at <= ?",
					id, Available, at, at.Add(reminderLead)).
				Update("reminded_at", at)
			if claim.Error != nil || claim.RowsAffected == 0 {
				return claim.Error
			}
			var c UserCoupon
			if err := current(tx, true).Take(&c, id).Error; err != nil {
				return err
			}
			if !tx.NowFunc().Before(c.ExpiresAt) {
				return tx.Model(&c).Updates(map[string]any{"status": Expired, "reminded_at": nil}).Error
			}
			return notify.Enqueue(tx, notify.Event{
				Type: notify.CouponExpiry, BusinessID: c.ID, UserID: c.UserID,
				NotBefore: c.ExpiresAt.Add(-reminderLead), ExpiresAt: c.ExpiresAt,
				Data: map[string]string{"name": c.Name, "expires_at": c.ExpiresAt.In(beijing).Format(time.DateTime)},
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

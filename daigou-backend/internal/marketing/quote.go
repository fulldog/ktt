package marketing

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"sort"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
)

type Line struct {
	SKUID      uint64 `json:"sku_id"`
	ProductID  uint64 `json:"product_id"`
	PriceCents int64  `json:"price_cents"`
	Qty        int64  `json:"qty"`
}

// Input must be built by the order service from server prices and approved policy.
// The zero policy allows a trial order with no promotions or rewards.
type Input struct {
	Enabled       bool   `json:"enabled"`
	UserID        uint64 `json:"user_id"`
	GroupID       uint64 `json:"group_id"`
	UserCouponID  uint64 `json:"user_coupon_id"`
	RuleID        uint64 `json:"rule_id"`
	ActivityID    uint64 `json:"activity_id"`
	PointsPerYuan int64  `json:"points_per_yuan"`
	GrowthPerYuan int64  `json:"growth_per_yuan"`
	ValidDays     int    `json:"valid_days"`
	Lines         []Line `json:"lines"`
}

type UnitKey struct {
	SKUID uint64 `json:"sku_id"`
	Seq   int64  `json:"unit_seq"`
}

type Unit struct {
	UnitKey
	DiscountCents int64 `json:"discount_cents"`
	NetCents      int64 `json:"net_cents"`
}

type Pricing struct {
	Version       string `json:"version"`
	RuleVersion   uint64 `json:"rule_version"`
	OriginalCents int64  `json:"original_cents"`
	DiscountCents int64  `json:"discount_cents"`
	PayableCents  int64  `json:"payable_cents"`
	Units         []Unit `json:"units"`
}

type allocation struct {
	Line
	eligible  bool
	discount  int64
	remainder int64
}

func validID(id uint64) bool { return id > 0 && id <= math.MaxInt64 }

func current(db *gorm.DB, lock bool) *gorm.DB {
	if lock {
		return db.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return db
}

func fingerprint(v any) string {
	b, _ := json.Marshal(v) // Only integer/string structs and slices.
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// divProduct computes floor(a*b/d) and the exact remainder without overflowing
// the intermediate product. Callers ensure the quotient fits int64.
func divProduct(a, b, d int64) (int64, int64) {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	q, r := bits.Div64(hi, lo, uint64(d))
	return int64(q), int64(r)
}

// Quote never reserves resources. Revalidate the returned version in Reserve.
func Quote(db *gorm.DB, in Input) (Pricing, error) {
	return price(db, in, false)
}

// Gate only new benefits. Existing orders settle from their original snapshot,
// even if the operator has since stopped marketing.
func requireMarketing(db *gorm.DB) (uint64, error) {
	rules, err := settings.Current(db)
	if err != nil {
		return 0, err
	}
	if !rules.MarketingEnabled {
		return 0, catalog.ErrConflict
	}
	return rules.Version, nil
}

func price(db *gorm.DB, in Input, lock bool) (Pricing, error) {
	var p Pricing
	var choices int
	for _, id := range []uint64{in.RuleID, in.UserCouponID, in.ActivityID} {
		if id != 0 {
			if !validID(id) {
				return p, catalog.ErrInvalid
			}
			choices++
		}
	}
	if choices > 1 || len(in.Lines) == 0 || len(in.Lines) > 500 || !validID(in.UserID) ||
		in.ValidDays < 0 || in.ValidDays > 3650 || in.PointsPerYuan < 0 || in.PointsPerYuan > 10000 ||
		in.GrowthPerYuan < 0 || in.GrowthPerYuan > 10000 {
		return p, catalog.ErrInvalid
	}
	if !in.Enabled && (choices != 0 || in.PointsPerYuan != 0 || in.GrowthPerYuan != 0) {
		return p, catalog.ErrConflict
	}
	var policyVersion uint64
	if in.Enabled {
		var err error
		policyVersion, err = requireMarketing(db)
		if err != nil {
			return p, err
		}
	}
	lines := make([]allocation, len(in.Lines))
	var qty int64
	seen := map[uint64]bool{}
	for i, l := range in.Lines {
		if !validID(l.ProductID) || !validID(l.SKUID) || seen[l.SKUID] || l.PriceCents <= 0 || l.PriceCents > 1e12 || l.Qty <= 0 || l.Qty > 10000-qty {
			return p, catalog.ErrInvalid
		}
		seen[l.SKUID] = true
		qty += l.Qty
		lines[i].Line = l
		p.OriginalCents += l.PriceCents * l.Qty
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].SKUID < lines[j].SKUID })
	in.Lines = make([]Line, len(lines))
	for i := range lines {
		in.Lines[i] = lines[i].Line
	}
	switch {
	case in.ActivityID != 0:
		a, err := checkActivity(db, in, qty, lock)
		if err != nil {
			return p, err
		}
		p.RuleVersion = a.Version
		for i, item := range a.Products {
			l := &lines[i]
			l.discount = (l.PriceCents - item.PriceCents) * l.Qty
			p.DiscountCents += l.discount
		}
	case in.UserCouponID != 0:
		var c UserCoupon
		if err := current(db, lock).Where("user_id = ?", in.UserID).Take(&c, in.UserCouponID).Error; err != nil {
			return p, err
		}
		if c.Status != Available || !db.NowFunc().Before(c.ExpiresAt) || p.OriginalCents < c.MinCents {
			return p, catalog.ErrConflict
		}
		p.RuleVersion = c.Version
		p.DiscountCents = c.OffCents
		if c.Type == Percent {
			p.DiscountCents, _ = divProduct(p.OriginalCents, 10000-c.PayBPS, 10000)
		}
		for i := range lines {
			lines[i].eligible = true
		}
		if !distribute(lines, p.DiscountCents, p.OriginalCents) {
			return p, catalog.ErrConflict
		}
	case in.RuleID != 0:
		var rule DiscountRule
		if err := current(db, lock).Take(&rule, in.RuleID).Error; err != nil {
			return p, err
		}
		if !rule.Enabled || !rule.active(db.NowFunc()) {
			return p, catalog.ErrConflict
		}
		var products []DiscountRuleProduct
		if err := current(db, lock).Where("rule_id = ?", rule.ID).Find(&products).Error; err != nil {
			return p, err
		}
		eligible := map[uint64]bool{}
		for _, v := range products {
			eligible[v.ProductID] = true
		}
		var count, base int64
		for i, l := range lines {
			if eligible[l.ProductID] {
				lines[i].eligible = true
				count += l.Qty
				base += l.PriceCents * l.Qty
			}
		}
		if count < rule.MinQty {
			return p, catalog.ErrConflict
		}
		p.RuleVersion = rule.Version
		p.DiscountCents, _ = divProduct(base, 10000-rule.PayBPS, 10000)
		if !distribute(lines, p.DiscountCents, base) {
			return p, catalog.ErrConflict
		}
	}
	p.PayableCents = p.OriginalCents - p.DiscountCents
	for _, l := range lines {
		for n := int64(1); n <= l.Qty; n++ {
			off := l.discount / l.Qty
			if n <= l.discount%l.Qty {
				off++
			}
			p.Units = append(p.Units, Unit{UnitKey{l.SKUID, n}, off, l.PriceCents - off})
		}
	}
	p.Version = fingerprint(struct {
		Input
		Pricing
		PolicyVersion uint64 `json:"policy_version,omitempty"`
	}{in, p, policyVersion})
	return p, nil
}

// Hamilton apportionment on lines first. Equal remainders keep ascending SKU
// order; the first unit sequences within each line receive the residual cents.
func distribute(lines []allocation, discount, base int64) bool {
	if discount <= 0 || discount >= base {
		return false
	}
	var eligible []*allocation
	left := discount
	for i := range lines {
		l := &lines[i]
		if !l.eligible {
			continue
		}
		l.discount, l.remainder = divProduct(discount, l.PriceCents*l.Qty, base)
		left -= l.discount
		eligible = append(eligible, l)
	}
	sort.SliceStable(eligible, func(i, j int) bool { return eligible[i].remainder > eligible[j].remainder })
	for i := int64(0); i < left; i++ {
		eligible[i].discount++
	}
	return true
}

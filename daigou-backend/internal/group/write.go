package group

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

type ItemInput struct {
	ProductID  uint64 `json:"product_id"`
	SKUID      uint64 `json:"sku_id" binding:"required"`
	PriceCents int64  `json:"price_cents" binding:"required"`
	LimitQty   int64  `json:"limit_qty" binding:"required"`
}

type GroupRequest struct {
	LeaderID       uint64      `json:"leader_id"`
	Version        uint64      `json:"version"`
	Title          string      `json:"title" maxLength:"128"`
	ZoneID         uint64      `json:"zone_id"`
	MinQuantity    int64       `json:"min_quantity"`
	CutoffAt       time.Time   `json:"cutoff_at"`
	PickupStart    time.Time   `json:"pickup_start"`
	PickupEnd      time.Time   `json:"pickup_end"`
	PickupPointIDs []uint64    `json:"pickup_point_ids"`
	PickupNote     string      `json:"pickup_note" maxLength:"512"`
	Items          []ItemInput `json:"items"`
}

type actor struct {
	kind, trace string
	id          uint64
}

func caller(c *gin.Context, admin bool) actor {
	a := actor{kind: "user", id: c.GetUint64("user_id"), trace: c.Writer.Header().Get(response.TraceHeader)}
	if admin {
		a.kind, a.id = "admin", c.GetUint64("admin_id")
	}
	return a
}

type snapshot struct {
	Group
	Items []Item `json:"items,omitempty"`
}

func (a actor) audit(tx *gorm.DB, action string, before, after snapshot) error {
	log := foundation.AuditLog{ActorType: a.kind, ActorID: a.id, TraceID: a.trace,
		ObjectType: "group", ObjectID: after.ID, Action: action}
	if before.ID != 0 {
		b, err := json.Marshal(before)
		if err != nil {
			return err
		}
		log.BeforeSummary = string(b)
	}
	b, err := json.Marshal(after)
	if err != nil {
		return err
	}
	log.AfterSummary = string(b)
	return tx.Create(&log).Error
}

func (r GroupRequest) terms(now time.Time) (snapshot, error) {
	g := Group{
		LeaderID: r.LeaderID, ZoneID: r.ZoneID, Title: strings.TrimSpace(r.Title),
		Status: "open", Decision: "pending", Version: 1, MinQuantity: r.MinQuantity,
		CutoffAt:       r.CutoffAt.UTC().Truncate(time.Millisecond),
		PickupStart:    r.PickupStart.UTC().Truncate(time.Millisecond),
		PickupEnd:      r.PickupEnd.UTC().Truncate(time.Millisecond),
		PickupPointIDs: r.PickupPointIDs, PickupNote: strings.TrimSpace(r.PickupNote),
	}
	if !validID(g.LeaderID) || !validID(g.ZoneID) || g.Title == "" || utf8.RuneCountInString(g.Title) > 128 ||
		utf8.RuneCountInString(g.PickupNote) > 512 || !g.CutoffAt.After(now) || g.PickupStart.Before(g.CutoffAt) ||
		!g.PickupEnd.After(g.PickupStart) || g.PickupEnd.In(beijing).Year() > 9999 ||
		len(g.PickupPointIDs) == 0 || len(g.PickupPointIDs) > 100 || len(r.Items) == 0 || len(r.Items) > 100 {
		return snapshot{}, catalog.ErrInvalid
	}
	slices.Sort(g.PickupPointIDs)
	for i, id := range g.PickupPointIDs {
		if !validID(id) || (i > 0 && g.PickupPointIDs[i-1] == id) {
			return snapshot{}, catalog.ErrInvalid
		}
	}
	var total, value int64
	items := make([]Item, len(r.Items))
	seen := map[uint64]bool{}
	for i, in := range r.Items {
		if !validID(in.SKUID) || seen[in.SKUID] || in.ProductID > math.MaxInt64 ||
			in.PriceCents <= 0 || in.LimitQty <= 0 || in.LimitQty > (math.MaxInt64-value)/in.PriceCents {
			return snapshot{}, catalog.ErrInvalid
		}
		seen[in.SKUID] = true
		value += in.LimitQty * in.PriceCents
		total += in.LimitQty
		items[i] = Item{ProductID: in.ProductID, SKUID: in.SKUID, PriceCents: in.PriceCents, LimitQty: in.LimitQty}
	}
	if g.MinQuantity <= 0 || g.MinQuantity > total {
		return snapshot{}, catalog.ErrInvalid
	}
	return snapshot{Group: g, Items: items}, nil
}

func (s snapshot) validate(tx *gorm.DB) error {
	ids := make([]uint64, len(s.Items))
	for i, item := range s.Items {
		ids[i] = item.SKUID
	}
	// Resolve optional product IDs first. Re-read under lock after the
	// parent products, matching the catalog's product -> SKU lock order.
	var initial []variant.SKU
	if err := tx.Select("id", "product_id").Where("id IN ?", ids).Find(&initial).Error; err != nil {
		return err
	}
	owners := make(map[uint64]uint64, len(initial))
	for _, sku := range initial {
		owners[sku.ID] = sku.ProductID
	}
	for i, item := range s.Items {
		id := owners[item.SKUID]
		if id == 0 {
			return gorm.ErrRecordNotFound
		}
		if item.ProductID != 0 && item.ProductID != id {
			return catalog.ErrInvalid
		}
		s.Items[i].ProductID = id
	}
	return lockOffer(tx, s.Group, s.Items, s.PickupPointIDs, true)
}

func save(c *gin.Context, db *gorm.DB, admin, update bool) (any, error) {
	a := caller(c, admin)
	if !validID(a.id) {
		return nil, endpoint.ErrForbidden
	}
	var id uint64
	if update {
		var err error
		id, err = catalog.PathID(c)
		if err != nil {
			return nil, err
		}
	}
	var req GroupRequest
	if !request.Decode(c, &req) || update != (req.Version != 0) {
		return nil, catalog.ErrInvalid
	}
	if !admin {
		if req.LeaderID != 0 && req.LeaderID != a.id {
			return nil, endpoint.ErrForbidden
		}
		req.LeaderID = a.id
	}
	var out Group
	err := db.Transaction(func(tx *gorm.DB) error {
		var before snapshot
		action := "group.create"
		if update {
			if err := tx.Clauses(writeLock).Take(&before.Group, id).Error; err != nil {
				return err
			}
			if !admin && before.LeaderID != a.id {
				return endpoint.ErrForbidden
			}
			var err error
			before.Items, err = lockedItems(tx, id, true)
			if err != nil {
				return err
			}
			if !admin {
				if err := authorize(tx, a.id, productIDs(before.Items), before.PickupPointIDs); err != nil {
					return err
				}
			}
			if req.Version != before.Version {
				return catalog.ErrConflict
			}
			if admin && req.transferOnly() {
				out, err = before.transfer(tx, a, req.LeaderID)
				return err
			}
			if req.LeaderID == 0 {
				req.LeaderID = before.LeaderID
			}
			if !before.open(tx.NowFunc()) || before.TradeLocked || slices.ContainsFunc(before.Items, func(i Item) bool {
				return i.ReservedQty != 0 || i.SoldQty != 0
			}) {
				return catalog.ErrConflict
			}
			action = "group.update"
		}
		next, err := req.terms(tx.NowFunc())
		if err != nil {
			return err
		}
		if update {
			next.CutoffReminderMinutes = before.CutoffReminderMinutes
		} else {
			rules, err := settings.Current(tx)
			if err != nil {
				return err
			}
			next.CutoffReminderMinutes = rules.CutoffReminderMinutes
		}
		if err := next.validate(tx); err != nil {
			return err
		}
		now := tx.NowFunc()
		if !next.open(now) || (update && !before.open(now)) {
			return catalog.ErrConflict
		}
		if update {
			next.ID, next.Version, next.CreatedAt = id, before.Version+1, before.CreatedAt
			// Struct updates preserve GORM's JSON serializer on pickup_point_ids.
			result := tx.Model(&Group{}).Where("id = ? AND version = ? AND status = ?", id, before.Version, "open").
				Select("LeaderID", "ZoneID", "Title", "Version", "MinQuantity", "CutoffAt",
					"PickupStart", "PickupEnd", "PickupPointIDs", "PickupNote").Updates(&next.Group)
			if err := changed(result); err != nil {
				return err
			}
			if err := tx.Where("group_id = ?", id).Delete(&Item{}).Error; err != nil {
				return err
			}
		} else if err := tx.Create(&next.Group).Error; err != nil {
			return err
		}
		for i := range next.Items {
			next.Items[i].GroupID = next.ID
		}
		if err := tx.CreateInBatches(&next.Items, 50).Error; err != nil {
			return err
		}
		if !update {
			if err := next.enqueue(tx, notify.GroupOpen); err != nil {
				return err
			}
		}
		if !next.CutoffAt.Equal(before.CutoffAt) {
			if err := next.enqueue(tx, notify.Cutoff); err != nil {
				return err
			}
		}
		out = next.Group
		return a.audit(tx, action, before, next)
	})
	return out.present(db.NowFunc()), err
}

func changed(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return catalog.ErrConflict
	}
	return nil
}

func (r GroupRequest) transferOnly() bool {
	return validID(r.LeaderID) && r.Title == "" && r.ZoneID == 0 && r.MinQuantity == 0 &&
		r.CutoffAt.IsZero() && r.PickupStart.IsZero() && r.PickupEnd.IsZero() &&
		r.PickupPointIDs == nil && r.Items == nil && r.PickupNote == ""
}

// Operations can reassign responsibility without rewriting any trade terms.
func (s snapshot) transfer(tx *gorm.DB, a actor, leaderID uint64) (Group, error) {
	if s.Status != "open" && s.Status != "closed" && s.Status != "ready" {
		return Group{}, catalog.ErrConflict
	}
	if err := authorize(tx, leaderID, productIDs(s.Items), s.PickupPointIDs); err != nil {
		return Group{}, err
	}
	if leaderID == s.LeaderID {
		return s.Group, nil
	}
	next := s
	next.LeaderID, next.Version = leaderID, s.Version+1
	result := tx.Model(&Group{}).Where("id = ? AND version = ?", s.ID, s.Version).
		Updates(map[string]any{"leader_id": leaderID, "version": next.Version})
	if err := changed(result); err != nil {
		return Group{}, err
	}
	return next.Group, a.audit(tx, "group.transfer", s, next)
}

// Package report provides desensitized order exports (A54) and dashboard summaries (A75).
package report

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
)

var beijing = time.FixedZone("CST", 8*3600)

// Routes returns the back-office reporting routes registered under /admin/v1.
func Routes() []endpoint.Route {
	return []endpoint.Route{
		{Code: "A54", Method: http.MethodGet, Path: "/order-exports", Name: "导出订单明细", Handler: exportOrders},
		{Code: "A75", Method: http.MethodGet, Path: "/dashboard/summary", Name: "经营指标汇总", Handler: summary},
	}
}

type adminScope struct {
	adminID    uint64
	roleCode   string
	crossPoint bool
	pointID    uint64
}

// authorize verifies that the caller is an enabled admin holding the required
// permission code. Only admin and roles ending with "finance" may query across
// pickup points; all other accounts must be bound to an enabled pickup point.
func authorize(c *gin.Context, db *gorm.DB, permCode string) (adminScope, error) {
	adminID := c.GetUint64("admin_id")
	if adminID == 0 {
		return adminScope{}, endpoint.ErrForbidden
	}
	var acct struct {
		RoleID        uint64
		RoleCode      string
		PointAssigned bool
		PickupPointID uint64
	}
	err := db.Table("t_admin a").
		Select("a.role_id, r.code AS role_code, a.point_assigned, a.pickup_point_id").
		Joins("JOIN t_role r ON a.role_id = r.id").
		Where("a.id = ? AND a.enabled = ?", adminID, true).
		Take(&acct).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return adminScope{}, endpoint.ErrForbidden
	}
	if err != nil {
		return adminScope{}, err
	}

	var granted int64
	err = db.Table("t_role_permission rp").
		Joins("JOIN t_permission p ON p.id = rp.permission_id").
		Where("rp.role_id = ? AND p.code = ?", acct.RoleID, permCode).
		Count(&granted).Error
	if err != nil {
		return adminScope{}, err
	}
	if granted == 0 {
		return adminScope{}, endpoint.ErrForbidden
	}

	sc := adminScope{
		adminID:  adminID,
		roleCode: acct.RoleCode,
	}
	if acct.RoleCode == "admin" || strings.HasSuffix(acct.RoleCode, "finance") {
		sc.crossPoint = true
		return sc, nil
	}
	if !acct.PointAssigned || acct.PickupPointID == 0 {
		return adminScope{}, endpoint.ErrForbidden
	}
	activeID, err := pickup.ActiveID(db, acct.PickupPointID)
	if err != nil {
		return adminScope{}, err
	}
	if activeID == 0 {
		return adminScope{}, endpoint.ErrForbidden
	}
	sc.pointID = activeID
	return sc, nil
}

type timeWindow struct {
	from *time.Time
	to   *time.Time
}

func parseWindow(c *gin.Context) (timeWindow, error) {
	var w timeWindow
	if raw, ok := c.GetQuery("from"); ok {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return w, catalog.ErrInvalid
		}
		utc := t.UTC()
		w.from = &utc
	}
	if raw, ok := c.GetQuery("to"); ok {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return w, catalog.ErrInvalid
		}
		utc := t.UTC()
		w.to = &utc
	}
	if w.from != nil && w.to != nil && !w.from.Before(*w.to) {
		return w, catalog.ErrInvalid
	}
	return w, nil
}

func (w timeWindow) apply(q *gorm.DB, col string) *gorm.DB {
	if w.from != nil {
		q = q.Where(col+" >= ?", *w.from)
	}
	if w.to != nil {
		q = q.Where(col+" < ?", *w.to)
	}
	return q
}

func parseOptionalID(c *gin.Context, name string) (uint64, error) {
	raw, ok := c.GetQuery(name)
	if !ok {
		return 0, nil
	}
	id, err := strconv.ParseUint(raw, 10, 63)
	if err != nil || id == 0 {
		return 0, catalog.ErrInvalid
	}
	return id, nil
}

func formatBeijing(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(beijing).Format(time.RFC3339)
}

func formatBeijingPtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.In(beijing).Format(time.RFC3339)
}

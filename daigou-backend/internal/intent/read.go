package intent

import (
	"strconv"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
)

func validStatus(s string) bool {
	return s == pending || s == processing || s == completed || s == rejected
}

func withItems(q *gorm.DB) *gorm.DB {
	return q.Preload("Items", func(db *gorm.DB) *gorm.DB { return db.Order("id") })
}

// @Summary C25 提交人或有权受理的团长查看意向进度
// @Tags 小程序意向
// @Security UserBearer
// @Produce json
// @Param id path int true "意向 ID"
// @Success 200 {object} catalog.Response{data=Request}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /api/v1/purchase-requests/{id} [get]
func detail(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var r Request
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(readLock).Take(&r, id).Error; err != nil {
			return err
		}
		if uid != r.UserID {
			if err := r.checkLeader(tx, uid); err != nil {
				return err
			}
		}
		return tx.Where("request_id = ?", id).Order("id").Find(&r.Items).Error
	})
	if err != nil {
		return nil, err
	}
	r.displayTimes()
	return r, nil
}

type scope uint8

const (
	mine scope = iota
	leader
	admin
)

func visible(c *gin.Context, tx *gorm.DB, view scope) (*gorm.DB, error) {
	uid := c.GetUint64("user_id")
	if view == admin && c.GetUint64("admin_id") == 0 || view != admin && uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	q := tx.Model(&Request{})
	if status, ok := c.GetQuery("status"); ok {
		if !validStatus(status) {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("status = ?", status)
	}
	for _, key := range []string{"group_id", "assignee_id"} {
		if raw, ok := c.GetQuery(key); ok {
			id, err := strconv.ParseUint(raw, 10, 63)
			if err != nil || key == "assignee_id" && view != admin {
				return nil, catalog.ErrInvalid
			}
			q = q.Where(map[string]any{key: id})
		}
	}
	switch view {
	case mine:
		return q.Where("user_id = ?", uid), nil
	case leader:
		return leaderQuery(tx, q, uid)
	case admin:
		return q, nil
	default:
		return nil, endpoint.ErrForbidden
	}
}

// Paginate the grouped result, not the source lines. The minimum line ID is
// unique per bucket and supplies catalog.Paginate's stable tie-breaker.
func summaryQuery(tx, q *gorm.DB) *gorm.DB {
	buckets := tx.Table("t_purchase_request_item AS i").
		Joins("JOIN (?) AS r ON r.id = i.request_id", q.Select("id, group_id, assignee_id")).
		Select(`MIN(i.id) AS id, r.group_id, r.assignee_id, i.name, i.spec, i.unit,
			SUM(i.quantity) AS quantity, COUNT(DISTINCT i.request_id) AS request_count`).
		Group("r.group_id, r.assignee_id, i.name, i.spec, i.unit")
	return tx.Table("(?) AS buckets", buckets)
}

func list(c *gin.Context, db *gorm.DB, view scope, summary bool) (any, error) {
	var page catalog.Page
	err := db.Transaction(func(tx *gorm.DB) error {
		q, err := visible(c, tx, view)
		if err != nil {
			return err
		}
		if summary {
			var rows []Summary
			page, err = catalog.Paginate(c, summaryQuery(tx, q), &rows)
			return err
		}
		var rows []Request
		page, err = catalog.Paginate(c, withItems(q).Order("created_at DESC"), &rows)
		if err != nil {
			return err
		}
		for i := range rows {
			rows[i].displayTimes()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

package admin

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

var (
	errInput     = errors.New("invalid parameters")
	errForbidden = errors.New("permission denied")
	errConflict  = errors.New("resource conflict")
)

func duplicate(err error) bool {
	var my *mysql.MySQLError
	var sqlite interface{ Code() int }
	return errors.Is(err, gorm.ErrDuplicatedKey) ||
		(errors.As(err, &my) && my.Number == 1062) ||
		(errors.As(err, &sqlite) && sqlite.Code() == 2067) // SQLITE_CONSTRAINT_UNIQUE
}

type operation func(*gin.Context, *gorm.DB) (any, error)

// Mount applies the same live account and role checks as the built-in routes.
func Mount(g *gin.RouterGroup, db *gorm.DB, key []byte, route endpoint.Route) {
	h := &handler{db: db, key: key}
	g.Handle(route.Method, route.Path, h.require(route.Code, func(c *gin.Context, db *gorm.DB) (any, error) {
		endpoint.Serve(c, db, route.Handler)
		return nil, nil
	}))
}

// Resolve grants on every request. Removing a grant must also affect tokens
// that were issued before the change.
func (h *handler) require(code string, next operation) gin.HandlerFunc {
	return func(c *gin.Context) {
		a, err := h.bearer(c)
		if err != nil {
			fail(c, err)
			return
		}
		db := h.db.WithContext(c.Request.Context())
		var n int64
		if err := permissionsFor(db, a.RoleID).Where("t_permission.code = ?", code).Count(&n).Error; err != nil {
			fail(c, err)
			return
		}
		if n != 1 {
			fail(c, errForbidden)
			return
		}
		c.Set("admin_id", a.ID)
		point, err := pickup.ActiveID(db, a.assignedPoint())
		if err != nil {
			fail(c, err)
			return
		}
		c.Set("pickup_point_id", point)
		data, err := next(c, db)
		if c.Writer.Written() {
			return
		}
		if err != nil {
			fail(c, err)
			return
		}
		response.JSON(c, http.StatusOK, 0, "ok", data)
	}
}

func audit(c *gin.Context, tx *gorm.DB, object string, id uint64, action, before, after string) error {
	return catalog.Audit(c, tx, object, id, action, before, after)
}

func pathID(c *gin.Context) (uint64, error) {
	return catalog.PathID(c)
}

type Page = catalog.Page

func paginate(c *gin.Context, query *gorm.DB, list any) (Page, error) {
	return catalog.Paginate(c, query, list)
}

// Serialize role assignment and removal on the same row, including when
// there are currently no accounts to lock.
func mutableRole(tx *gorm.DB, id uint64) (role, error) {
	var r role
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&r, id).Error; err != nil {
		return role{}, err
	}
	if r.Code == "admin" {
		return role{}, errConflict
	}
	return r, nil
}

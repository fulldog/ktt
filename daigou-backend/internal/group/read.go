package group

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
)

type Card struct {
	Group
	CoverURL string `json:"cover_url"`
}

type ItemView struct {
	Item
	ProductName string `json:"product_name"`
	SpecKey     string `json:"spec_key"`
	Available   int64  `json:"available"`
}

type Detail struct {
	Card
	Items        []ItemView     `json:"items"`
	PickupPoints []pickup.Point `json:"pickup_points"`
	CanJoin      bool           `json:"can_join"`
}

type Share struct {
	GroupID  uint64 `json:"group_id"`
	Title    string `json:"title"`
	CoverURL string `json:"cover_url"`
	Path     string `json:"path"`
}

// A group is one offer. Do not expose a partially hidden offer, even when
// another item matches the search, or count it before applying visibility.
func visible(db *gorm.DB) *gorm.DB {
	return db.Model(&Group{}).
		Where("zone_id IN (?)", db.Model(&catalog.Zone{}).Select("id").Where("enabled = ?", true)).
		Where("EXISTS (SELECT 1 FROM t_group_item i WHERE i.group_id = t_group.id)").
		Where(`NOT EXISTS (SELECT 1 FROM t_group_item i
			LEFT JOIN t_product p ON p.id = i.product_id AND p.deleted_at IS NULL AND p.published = ?
			LEFT JOIN t_sku s ON s.id = i.sku_id AND s.product_id = i.product_id AND s.active = ?
			WHERE i.group_id = t_group.id AND (p.id IS NULL OR p.zone_id <> t_group.zone_id OR s.id IS NULL))`, true, true)
}

func listQuery(c *gin.Context, db *gorm.DB, admin bool, now time.Time) (*gorm.DB, error) {
	query := db.Model(&Group{})
	if !admin {
		query = visible(db)
	}
	for _, key := range []string{"zone_id", "category_id", "leader_id"} {
		raw, ok := c.GetQuery(key)
		if !ok {
			continue
		}
		id, err := strconv.ParseUint(raw, 10, 63)
		if err != nil || id == 0 {
			return nil, catalog.ErrInvalid
		}
		if key == "category_id" {
			query = query.Where(`EXISTS (SELECT 1 FROM t_group_item i JOIN t_product p ON p.id = i.product_id
				WHERE i.group_id = t_group.id AND p.category_id = ?)`, id)
		} else {
			query = query.Where(map[string]any{key: id})
		}
	}
	if keyword := strings.TrimSpace(c.Query("keyword")); keyword != "" {
		if utf8.RuneCountInString(keyword) > 128 {
			return nil, catalog.ErrInvalid
		}
		// Literal substring search: % and _ are not wildcards.
		query = query.Where("INSTR(LOWER(title), LOWER(?)) > 0", keyword)
	}
	switch status := c.Query("status"); status {
	case "":
	case "open":
		query = query.Where("status = ? AND cutoff_at > ?", "open", now)
	case "closed":
		query = query.Where("(status = ? OR (status = ? AND cutoff_at <= ?))", "closed", "open", now)
	case "ready", "completed", "cancelled":
		query = query.Where("status = ?", status)
	default:
		return nil, catalog.ErrInvalid
	}
	switch c.DefaultQuery("sort", "desc") {
	case "asc":
		return query.Order("created_at ASC"), nil
	case "desc":
		return query.Order("created_at DESC"), nil
	default:
		return nil, catalog.ErrInvalid
	}
}

// @Summary A31 后台分页查询代购团
// @Tags 后台代购团
// @Security AdminBearer
// @Produce json
// @Param leader_id query int false "团长 ID"
// @Param zone_id query int false "专区 ID"
// @Param category_id query int false "分类 ID"
// @Param keyword query string false "团名关键词"
// @Param status query string false "团状态" Enums(open,closed,ready,completed,cancelled)
// @Param sort query string false "开团时间排序" Enums(asc,desc) default(desc)
// @Param page query int false "页码" default(1)
// @Param page_size query int false "最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Card}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/groups [get]
func (s service) adminList(c *gin.Context, db *gorm.DB) (any, error) {
	return s.list(c, db, true)
}

// @Summary C13 按专区、分类和团名搜索，开团时间相同按 ID 升序
// @Tags 小程序代购团
// @Produce json
// @Param zone_id query int false "专区 ID"
// @Param category_id query int false "分类 ID"
// @Param leader_id query int false "团长 ID"
// @Param keyword query string false "团名关键词"
// @Param status query string false "团状态" Enums(open,closed,ready,completed,cancelled)
// @Param sort query string false "开团时间排序" Enums(asc,desc) default(desc)
// @Param page query int false "页码" default(1)
// @Param page_size query int false "最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Card}}
// @Failure 400,500 {object} catalog.Response
// @Router /api/v1/groups [get]
func (s service) publicList(c *gin.Context, db *gorm.DB) (any, error) {
	return s.list(c, db, false)
}

func (s service) list(c *gin.Context, db *gorm.DB, admin bool) (any, error) {
	var page catalog.Page
	err := db.Transaction(func(tx *gorm.DB) error {
		now := tx.NowFunc().UTC()
		q, err := listQuery(c, tx, admin, now)
		if err != nil {
			return err
		}
		var groups []Group
		page, err = catalog.Paginate(c, q, &groups)
		if err != nil {
			return err
		}
		ids := make([]uint64, len(groups))
		for i, g := range groups {
			ids[i] = g.ID
		}
		covers, err := s.coverURLs(tx, ids)
		if err != nil {
			return err
		}
		cards := make([]Card, len(groups))
		for i, g := range groups {
			cards[i] = Card{Group: g.present(now), CoverURL: covers[g.ID]}
		}
		page.List = cards
		return nil
	})
	return page, err
}

func (s service) coverURLs(tx *gorm.DB, ids []uint64) (map[uint64]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []struct{ GroupID, FileID uint64 }
	if err := tx.Table("t_group_item AS i").Select("i.group_id, m.file_id").
		Joins("JOIN t_product_media AS m ON m.product_id = i.product_id").
		Where("i.group_id IN ? AND m.usage = ?", ids, "cover").
		Order("i.group_id, i.id, m.sort").Scan(&rows).Error; err != nil {
		return nil, err
	}
	fileIDs := make(map[uint64]bool, len(rows))
	for _, row := range rows {
		fileIDs[row.FileID] = true
	}
	urls, err := s.files.ImageURLs(tx, keys(fileIDs))
	if err != nil {
		return nil, err
	}
	out := make(map[uint64]string, len(ids))
	for _, row := range rows {
		if out[row.GroupID] == "" {
			out[row.GroupID] = urls[row.FileID]
		}
	}
	return out, nil
}

// @Summary C38 查询启用的自提点，可按团限制可选范围
// @Description 未传 group_id 查询全部启用点；传入时校验团可见性、截止时间、团长身份及全部商品授权。无可选点返回空页。
// @Tags 小程序自提点
// @Produce json
// @Param group_id query int false "团 ID"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]pickup.Point}}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/pickup-points [get]
func PublicPoints(c *gin.Context, db *gorm.DB) (any, error) {
	values, supplied := c.GetQueryArray("group_id")
	if !supplied {
		return pickup.PublicList(c, db)
	}
	if len(values) != 1 {
		return nil, catalog.ErrInvalid
	}
	id, err := strconv.ParseUint(values[0], 10, 63)
	if err != nil || id == 0 {
		return nil, catalog.ErrInvalid
	}
	var page catalog.Page
	err = db.Transaction(func(tx *gorm.DB) error {
		ids, err := PointIDs(tx, id)
		if err != nil {
			return err
		}
		var rows []pickup.Point
		q := tx.Model(&pickup.Point{}).Where("enabled = ? AND id IN ?", true, ids)
		page, err = catalog.Paginate(c, q, &rows)
		return err
	})
	return page, err
}

// PointIDs returns only currently selectable group points, never a fallback to
// the complete directory. This is a read projection, not an order guarantee.
func PointIDs(db *gorm.DB, groupID uint64) ([]uint64, error) {
	if !validID(groupID) {
		return nil, catalog.ErrInvalid
	}
	var ids []uint64
	err := db.Transaction(func(tx *gorm.DB) error {
		var g Group
		if err := visible(tx).Clauses(readLock).Take(&g, groupID).Error; err != nil {
			return err
		}
		var items []Item
		if err := tx.Where("group_id = ?", groupID).Find(&items).Error; err != nil {
			return err
		}
		points, err := selectable(tx, g, productIDs(items))
		if err != nil {
			return err
		}
		ids = make([]uint64, len(points))
		for i, p := range points {
			ids[i] = p.ID
		}
		return nil
	})
	return ids, err
}

func selectable(tx *gorm.DB, g Group, products []uint64) ([]pickup.Point, error) {
	out := []pickup.Point{}
	if !g.open(tx.NowFunc()) {
		return out, nil
	}
	set, err := scopeSet(tx, g.LeaderID, readLock)
	if err != nil {
		return nil, err
	}
	var points []pickup.Point
	if err := tx.Clauses(readLock).Where("id IN ? AND enabled = ?", g.PickupPointIDs, true).
		Order("id").Find(&points).Error; err != nil {
		return nil, err
	}
	now := tx.NowFunc()
	if !g.open(now) {
		return out, nil
	}
	active := set.grants(now)
	for _, p := range points {
		if covers(active, products, p.ID) {
			out = append(out, p)
		}
	}
	return out, nil
}

// @Summary A33 后台团详情、团规则及判定
// @Tags 后台代购团
// @Security AdminBearer
// @Produce json
// @Param id path int true "团 ID"
// @Success 200 {object} catalog.Response{data=Detail}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/groups/{id} [get]
func (s service) adminDetail(c *gin.Context, db *gorm.DB) (any, error) {
	return s.detail(c, db, true)
}

// @Summary C16 团状态、规格团价、可订量和自提说明
// @Tags 小程序代购团
// @Produce json
// @Param id path int true "团 ID"
// @Success 200 {object} catalog.Response{data=Detail}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/groups/{id} [get]
func (s service) publicDetail(c *gin.Context, db *gorm.DB) (any, error) {
	return s.detail(c, db, false)
}

func (s service) detail(c *gin.Context, db *gorm.DB, admin bool) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var out Detail
	err = db.Transaction(func(tx *gorm.DB) error {
		q := tx.Model(&Group{})
		if !admin {
			q = visible(tx)
		}
		var g Group
		if err := q.Clauses(readLock).Take(&g, id).Error; err != nil {
			return err
		}
		covers, err := s.coverURLs(tx, []uint64{id})
		if err != nil {
			return err
		}
		out.CoverURL = covers[id]
		if err := tx.Table("t_group_item AS i").
			Select("i.*, p.name AS product_name, s.spec_key, s.available").
			Joins("LEFT JOIN t_product AS p ON p.id = i.product_id").
			Joins("LEFT JOIN t_sku AS s ON s.id = i.sku_id AND s.product_id = i.product_id AND s.active = ?", true).
			Where("i.group_id = ?", id).Order("i.id").Scan(&out.Items).Error; err != nil {
			return err
		}
		products := make(map[uint64]bool)
		hasStock := false
		for i := range out.Items {
			item := &out.Items[i]
			products[item.ProductID] = true
			item.Available = max(0, min(item.Available, item.LimitQty-item.ReservedQty-item.SoldQty))
			hasStock = hasStock || item.Available > 0
		}
		out.PickupPoints, err = selectable(tx, g, keys(products))
		if err != nil {
			return err
		}
		out.Group = g.present(tx.NowFunc())
		out.CanJoin = out.Status == "open" && hasStock && len(out.PickupPoints) > 0
		if admin || out.Status != "open" {
			points := tx.Where("id IN ?", g.PickupPointIDs)
			if !admin {
				points = points.Where("enabled = ?", true)
			}
			return points.Order("id").Find(&out.PickupPoints).Error
		}
		out.PickupPointIDs = make([]uint64, len(out.PickupPoints))
		for i, p := range out.PickupPoints {
			out.PickupPointIDs[i] = p.ID
		}
		return nil
	})
	return out, err
}

// @Summary C21 分享卡片（不含身份凭证，不代表报名资格）
// @Tags 小程序代购团
// @Produce json
// @Param id path int true "团 ID"
// @Success 200 {object} catalog.Response{data=Share}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/groups/{id}/share [get]
func (s service) share(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var card Share
	err = db.Transaction(func(tx *gorm.DB) error {
		var g Group
		if err := visible(tx).Select("id", "title").Take(&g, id).Error; err != nil {
			return err
		}
		covers, err := s.coverURLs(tx, []uint64{id})
		if err != nil {
			return err
		}
		card = Share{GroupID: g.ID, Title: g.Title, CoverURL: covers[g.ID], Path: detailPath(g.ID)}
		return nil
	})
	return card, err
}

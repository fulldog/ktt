package directory

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

type ProductCard struct {
	ID            uint64 `json:"id"`
	Name          string `json:"name"`
	ZoneID        uint64 `json:"zone_id"`
	CategoryID    uint64 `json:"category_id"`
	CoverURL      string `json:"cover_url"`
	MinPriceCents int64  `json:"min_price_cents"`
	Available     int64  `json:"available"`
}

// @Summary C14 分页筛选启用专区的在售商品
// @Description 按商品 ID 升序；起价（分）和可订总量仅统计当前有效 SKU。
// @Tags 小程序商品
// @Produce json
// @Param zone_id query int false "专区 ID"
// @Param category_id query int false "分类 ID"
// @Param tag_id query int false "标签 ID"
// @Param keyword query string false "商品名称包含的关键词，最多 128 字，% 和 _ 按原文匹配"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]ProductCard}}
// @Failure 400,500 {object} catalog.Response
// @Router /api/v1/products [get]
func (s Service) Products(c *gin.Context, db *gorm.DB) (any, error) {
	keyword := strings.TrimSpace(c.Query("keyword"))
	if !utf8.ValidString(keyword) || utf8.RuneCountInString(keyword) > 128 {
		return nil, catalog.ErrInvalid
	}
	var page catalog.Page
	err := db.Transaction(func(tx *gorm.DB) error {
		query := tx.Model(&catalog.Product{}).Select("id", "name", "zone_id", "category_id").
			Where("published = ? AND zone_id IN (?)", true,
				tx.Model(&catalog.Zone{}).Select("id").Where("enabled = ?", true))
		if keyword != "" {
			query = query.Where("INSTR(LOWER(name), LOWER(?)) > 0", keyword)
		}
		for _, key := range []string{"zone_id", "category_id", "tag_id"} {
			raw, ok := c.GetQuery(key)
			if !ok {
				continue
			}
			id, err := strconv.ParseUint(raw, 10, 63)
			if err != nil || id == 0 {
				return catalog.ErrInvalid
			}
			if key == "tag_id" {
				query = query.Where("id IN (?)", tx.Model(&catalog.ProductTag{}).
					Select("product_id").Where("tag_id = ?", id))
			} else {
				query = query.Where(map[string]any{key: id})
			}
		}
		var cards []ProductCard
		var err error
		page, err = catalog.Paginate(c, query, &cards)
		if err != nil || len(cards) == 0 {
			return err
		}
		return s.fillCards(tx, cards)
	})
	return page, err
}

// Aggregate only the current page, independently of media and tags so that
// multiple attachments cannot inflate the available quantity or page total.
func (s Service) fillCards(db *gorm.DB, cards []ProductCard) error {
	ids := make([]uint64, len(cards))
	byID := make(map[uint64]*ProductCard, len(cards))
	for i := range cards {
		ids[i] = cards[i].ID
		byID[ids[i]] = &cards[i]
	}
	var prices []struct {
		ProductID     uint64
		MinPriceCents int64
		Available     int64
	}
	if err := db.Model(&variant.SKU{}).
		Select("product_id, MIN(price_cents) AS min_price_cents, SUM(available) AS available").
		Where("product_id IN ? AND active = ?", ids, true).
		Group("product_id").Find(&prices).Error; err != nil {
		return err
	}
	for _, p := range prices {
		card := byID[p.ProductID]
		card.MinPriceCents, card.Available = p.MinPriceCents, p.Available
	}

	var covers []media.ProductMedia
	if err := db.Select("product_id", "file_id").Where("product_id IN ?", ids).
		Where(&media.ProductMedia{Usage: "cover"}).Find(&covers).Error; err != nil {
		return err
	}
	fileIDs := make([]uint64, len(covers))
	for i, cover := range covers {
		fileIDs[i] = cover.FileID
	}
	urls, err := s.Files.ImageURLs(db, fileIDs)
	if err != nil {
		return err
	}
	for _, cover := range covers {
		byID[cover.ProductID].CoverURL = urls[cover.FileID]
	}
	return nil
}

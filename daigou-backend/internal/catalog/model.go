// Package catalog owns product identity and the lock shared by product,
// specification, stock and media mutations.
package catalog

import (
	"errors"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

var (
	ErrInvalid  = errors.New("invalid catalog input")
	ErrConflict = errors.New("catalog state conflict")
)

type Zone struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"size:64;not null" json:"name"`
	ImageURL    string    `gorm:"size:1024;not null" json:"image_url"`
	ImageFileID uint64    `gorm:"not null;default:0" json:"image_file_id"`
	Sort        int       `gorm:"not null" json:"sort"`
	Enabled     bool      `gorm:"not null" json:"enabled"`
	CreatedAt   time.Time `json:"-"`
	UpdatedAt   time.Time `json:"-"`
}

func (Zone) TableName() string { return "t_zone" }

type Category struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	Name      string    `gorm:"size:64;not null" json:"name"`
	Sort      int       `gorm:"not null" json:"sort"`
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
}

func (Category) TableName() string { return "t_category" }

type Tag struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	Name      string    `gorm:"size:64;not null;uniqueIndex" json:"name"`
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
}

func (Tag) TableName() string { return "t_tag" }

type Product struct {
	ID         uint64         `gorm:"primaryKey" json:"id"`
	Name       string         `gorm:"size:128;not null" json:"name"`
	CategoryID uint64         `gorm:"not null;index" json:"category_id"`
	ZoneID     uint64         `gorm:"not null;index" json:"zone_id"`
	Content    string         `gorm:"type:text;not null" json:"content"`
	Published  bool           `gorm:"not null" json:"published"`
	CreatedAt  time.Time      `json:"-"`
	UpdatedAt  time.Time      `json:"-"`
	DeletedAt  gorm.DeletedAt `gorm:"index" json:"-"`
}

func (Product) TableName() string { return "t_product" }

type ProductTag struct {
	ID        uint64 `gorm:"primaryKey"`
	ProductID uint64 `gorm:"not null;uniqueIndex:uk_product_tag"`
	TagID     uint64 `gorm:"not null;uniqueIndex:uk_product_tag;index"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (ProductTag) TableName() string { return "t_product_tag" }

func Models() []any {
	return []any{&Zone{}, &Category{}, &Tag{}, &Product{}, &ProductTag{}}
}

func LockProduct(tx *gorm.DB, id uint64) (Product, error) {
	var p Product
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&p, id).Error
	return p, err
}

func PathID(c *gin.Context) (uint64, error) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 63)
	if err != nil || id == 0 {
		return 0, ErrInvalid
	}
	return id, nil
}

func Audit(c *gin.Context, tx *gorm.DB, object string, id uint64, action, before, after string) error {
	return tx.Create(&foundation.AuditLog{
		ActorType: "admin", ActorID: c.GetUint64("admin_id"), ObjectType: object, ObjectID: id,
		Action: action, BeforeSummary: before, AfterSummary: after,
		TraceID: c.Writer.Header().Get(response.TraceHeader),
	}).Error
}

// Response is the common HTTP envelope for catalog Swagger definitions.
type Response struct {
	Code    int    `json:"code"`
	Msg     string `json:"msg"`
	Data    any    `json:"data"`
	TraceID string `json:"trace_id"`
}

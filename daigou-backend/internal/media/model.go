// Package media owns upload metadata and ordered product attachments.
package media

import (
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/pkg/storage"
)

const (
	temporary = "temporary"
	bound     = "bound"
	cover     = "cover"
	detail    = "detail"
)

type UploadFile struct {
	ID          uint64 `gorm:"primaryKey"`
	StorageKey  string `gorm:"size:64;not null;uniqueIndex" json:"-"`
	Type        string `gorm:"size:16;not null"`
	MIMEType    string `gorm:"size:64;not null"`
	Size        int64  `gorm:"not null"`
	Status      string `gorm:"size:16;not null"`
	ContentRefs int64  `gorm:"not null;default:0" json:"-"`
	UploaderID  uint64 `gorm:"not null" json:"-"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (UploadFile) TableName() string { return "t_upload_file" }

type ProductMedia struct {
	ID        uint64 `gorm:"primaryKey"`
	ProductID uint64 `gorm:"not null;uniqueIndex:uk_media_sort;uniqueIndex:uk_media_file"`
	FileID    uint64 `gorm:"not null;uniqueIndex:uk_media_file;index"`
	Usage     string `gorm:"size:16;not null"`
	Sort      int    `gorm:"not null;uniqueIndex:uk_media_sort"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (ProductMedia) TableName() string { return "t_product_media" }

func Models() []any { return []any{&UploadFile{}, &ProductMedia{}} }

type Service struct {
	local   storage.Local
	baseURL string
}

func New(dir, baseURL string) *Service {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "/media"
	}
	return &Service{local: storage.Local{Dir: dir}, baseURL: baseURL}
}

func (s *Service) Serve(c *gin.Context) {
	s.local.Serve(c.Writer, c.Request, c.Param("key"))
}

type FileInfo struct {
	FileID   uint64 `json:"file_id"`
	Type     string `json:"type" enums:"image,video"`
	MIMEType string `json:"mime_type"`
	Size     int64  `json:"size"`
	URL      string `json:"url"`
}

type UploadResult struct {
	FileInfo
	Status string `json:"status"`
}

type DeleteResult struct {
	FileID uint64 `json:"file_id"`
}

type Item struct {
	FileInfo
	Usage string `json:"usage" enums:"cover,detail"`
	Sort  int    `json:"sort" minimum:"1"`
}

func (s *Service) info(f UploadFile) FileInfo {
	return FileInfo{
		FileID: f.ID, Type: f.Type, MIMEType: f.MIMEType,
		Size: f.Size, URL: s.baseURL + "/" + f.StorageKey,
	}
}

// List is shared by the admin and public detail endpoints. Callers check
// product visibility; upload status, local paths and actor IDs stay private.
func (s *Service) List(db *gorm.DB, productID uint64) ([]Item, error) {
	var rows []struct {
		UploadFile
		Usage string
		Sort  int
	}
	err := db.Table("t_product_media AS m").
		Select("f.id, f.storage_key, f.type, f.mime_type, f.size, m.usage, m.sort").
		Joins("JOIN t_upload_file AS f ON f.id = m.file_id").
		Where("m.product_id = ? AND f.status = ?", productID, bound).
		Order("m.sort").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	items := make([]Item, len(rows))
	for i, row := range rows {
		items[i] = Item{FileInfo: s.info(row.UploadFile), Usage: row.Usage, Sort: row.Sort}
	}
	return items, nil
}

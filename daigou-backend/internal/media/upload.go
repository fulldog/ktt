package media

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/pkg/storage"
)

const maxRequestSize = storage.MaxVideoSize + (64 << 10)

// @Summary A28 上传商品图片或视频
// @Tags 后台商品媒体
// @Security AdminBearer
// @Accept mpfd
// @Produce json
// @Param file formData file true "单个 JPEG/PNG（≤5 MiB，≤2400 万像素）或 MP4（≤50 MiB）"
// @Success 200 {object} catalog.Response{data=UploadResult}
// @Failure 400,401,403,409,500 {object} catalog.Response
// @Router /admin/v1/uploads [post]
func (s *Service) Upload(c *gin.Context, db *gorm.DB) (any, error) {
	req := c.Request
	if req.ContentLength > maxRequestSize || c.ContentType() != "multipart/form-data" {
		return nil, catalog.ErrInvalid
	}
	req.Body = http.MaxBytesReader(c.Writer, req.Body, maxRequestSize)
	reader, err := req.MultipartReader()
	if err != nil {
		return nil, catalog.ErrInvalid
	}
	part, err := reader.NextRawPart()
	if err != nil || part.FormName() != "file" || part.FileName() == "" {
		return nil, catalog.ErrInvalid
	}
	stored, err := s.local.Save(part, part.FileName(), part.Header.Get("Content-Type"))
	if errors.Is(err, storage.ErrInvalid) {
		return nil, catalog.ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	discard := func(cause error) (any, error) {
		if err := s.local.Remove(stored.Key); err != nil {
			return nil, errors.Join(cause, err)
		}
		return nil, cause
	}
	// Reject extra parts, malformed terminators and oversized chunked epilogues.
	if _, err := reader.NextRawPart(); err != io.EOF {
		return discard(catalog.ErrInvalid)
	}
	if _, err := io.Copy(io.Discard, req.Body); err != nil {
		return discard(catalog.ErrInvalid)
	}

	file := UploadFile{
		StorageKey: stored.Key, MIMEType: stored.MIMEType, Type: stored.Type, Size: stored.Size,
		Status: temporary, UploaderID: c.GetUint64("admin_id"),
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&file).Error; err != nil {
			return err
		}
		return catalog.Audit(c, tx, "upload_file", file.ID, "upload.create", "", file.summary())
	})
	if err != nil {
		return discard(err)
	}
	return UploadResult{FileInfo: s.info(file), Status: file.Status}, nil
}

func (f UploadFile) summary() string {
	return fmt.Sprintf("%s %d bytes %s", f.MIMEType, f.Size, f.Status)
}

// @Summary A29 删除未引用的媒体文件
// @Tags 后台商品媒体
// @Security AdminBearer
// @Produce json
// @Param id path int true "文件 ID"
// @Success 200 {object} catalog.Response{data=DeleteResult}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/uploads/{id} [delete]
func (s *Service) Delete(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var finish func(bool) error
	err = db.Transaction(func(tx *gorm.DB) error {
		var file UploadFile
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&file, id).Error; err != nil {
			return err
		}
		if file.Status != temporary || file.ContentRefs != 0 {
			return catalog.ErrConflict
		}
		var refs int64
		if err := tx.Model(&ProductMedia{}).Where("file_id = ?", id).Count(&refs).Error; err != nil {
			return err
		}
		if refs != 0 {
			return catalog.ErrConflict
		}
		if err := tx.Delete(&file).Error; err != nil {
			return err
		}
		if err := catalog.Audit(c, tx, "upload_file", id, "upload.delete", file.summary(), ""); err != nil {
			return err
		}
		var stageErr error
		finish, stageErr = s.local.StageDelete(file.StorageKey)
		return stageErr
	})
	if finish != nil {
		if cleanupErr := finish(err == nil); cleanupErr != nil {
			return nil, errors.Join(err, cleanupErr)
		}
	}
	if err != nil {
		return nil, err
	}
	return DeleteResult{FileID: id}, nil
}

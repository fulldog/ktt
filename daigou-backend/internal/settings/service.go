package settings

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type Contact struct {
	Enabled      bool   `json:"enabled"`
	ServiceEntry string `json:"service_entry" example:"4001234567"`
}

type ServiceView struct {
	Contact
	Version     uint64     `json:"version"`
	EffectiveAt *time.Time `json:"effective_at,omitempty"`
	ApproverID  uint64     `json:"approver_id,omitempty"`
}

type ServiceChange struct {
	Version      *uint64 `json:"version" binding:"required" example:"0"`
	Enabled      *bool   `json:"enabled" binding:"required"`
	ServiceEntry string  `json:"service_entry" example:"4001234567"`
}

var contactPattern = regexp.MustCompile(`^(\+?[0-9]{6,15}|wechat:[a-zA-Z][a-zA-Z0-9_-]{5,19})$`)

func (s Contact) valid() bool {
	return (!s.Enabled && s.ServiceEntry == "") || contactPattern.MatchString(s.ServiceEntry)
}

func serviceView(s Contact, row foundation.SystemConfig) ServiceView {
	return ServiceView{Contact: s, Version: row.Version, ApproverID: row.ApproverID, EffectiveAt: effectiveAt(row)}
}

func readService(db *gorm.DB, version *uint64) (ServiceView, error) {
	row, err := configRow(db, serviceKey, version)
	if err != nil || row.ID == 0 {
		return ServiceView{}, err
	}
	var params struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal([]byte(row.Parameters), &params); err != nil || params.Enabled == nil {
		return ServiceView{}, errors.New("invalid persisted customer service parameters")
	}
	s := Contact{Enabled: *params.Enabled, ServiceEntry: row.ServiceEntry}
	if !s.valid() {
		return ServiceView{}, errors.New("invalid persisted customer service entry")
	}
	return serviceView(s, row), nil
}

// @Summary C56 查询客服入口（关闭时隐藏联系方式）
// @Tags 小程序客服
// @Produce json
// @Success 200 {object} catalog.Response{data=Contact}
// @Failure 500 {object} catalog.Response
// @Router /api/v1/customer-service [get]
func publicService(_ *gin.Context, db *gorm.DB) (any, error) {
	v, err := readService(db, nil)
	if !v.Enabled {
		return Contact{}, err
	}
	return v.Contact, err
}

// @Summary A113 查询独立客服配置
// @Tags 后台客服
// @Security AdminBearer
// @Produce json
// @Param version query int false "留空查当前，0 查初始版本"
// @Success 200 {object} catalog.Response{data=ServiceView}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/customer-service [get]
func getService(c *gin.Context, db *gorm.DB) (any, error) {
	v, err := queryVersion(c)
	if err != nil {
		return nil, err
	}
	return readService(db, v)
}

// @Summary A114 发布客服入口（电话或 wechat:客服号）
// @Tags 后台客服
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body ServiceChange true "客服独立版本，启用时必须提供联系方式"
// @Success 200 {object} catalog.Response{data=ServiceView}
// @Failure 400,401,403,409,500 {object} catalog.Response
// @Router /admin/v1/customer-service [put]
func publishService(c *gin.Context, db *gorm.DB) (any, error) {
	var req ServiceChange
	if !request.Decode(c, &req) || req.Version == nil || req.Enabled == nil {
		return nil, catalog.ErrInvalid
	}
	s := Contact{Enabled: *req.Enabled, ServiceEntry: strings.TrimSpace(req.ServiceEntry)}
	if !s.valid() {
		return nil, catalog.ErrInvalid
	}
	var result ServiceView
	err := db.Transaction(func(tx *gorm.DB) error {
		prev, err := configRow(tx, serviceKey, nil)
		if err != nil {
			return err
		}
		if prev.Version != *req.Version {
			return catalog.ErrConflict
		}
		row, err := appendConfig(c, tx, serviceKey, prev.Version+1, map[string]bool{"enabled": s.Enabled},
			s.ServiceEntry, "customer_service.publish")
		result = serviceView(s, row)
		return err
	})
	return result, err
}

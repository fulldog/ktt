package admin

import (
	"context"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

const (
	issuer       = "daigou-admin"
	accessToken  = "access"
	refreshToken = "refresh"
)

var (
	errInvalid  = errors.New("invalid admin credentials or session")
	errDisabled = errors.New("admin account disabled")
)

type handler struct {
	db  *gorm.DB
	key []byte
}

type claims struct {
	jwt.RegisteredClaims
	AdminID uint64 `json:"admin_id"`
	Version uint64 `json:"session_version"`
	Type    string `json:"type"`
}

func (h *handler) authenticate(ctx context.Context, req LoginRequest) (account, error) {
	var a account
	err := h.db.WithContext(ctx).Where("username = ?", req.Username).Take(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return account{}, errInvalid
	}
	if err != nil {
		return account{}, err
	}
	if bcrypt.CompareHashAndPassword([]byte(a.PasswordHash), []byte(req.Password)) != nil {
		return account{}, errInvalid
	}
	if !a.Enabled {
		return account{}, errDisabled
	}
	return a, nil
}

func (h *handler) session(ctx context.Context, raw, kind string) (account, error) {
	var c claims
	_, err := jwt.ParseWithClaims(raw, &c, func(*jwt.Token) (any, error) {
		return h.key, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(issuer), jwt.WithExpirationRequired())
	if err != nil || c.Type != kind || c.AdminID == 0 || c.Version == 0 {
		return account{}, errInvalid
	}

	var a account
	err = h.db.WithContext(ctx).Omit("PasswordHash").
		Where("id = ? AND session_version = ?", c.AdminID, c.Version).Take(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return account{}, errInvalid
	}
	if err != nil {
		return account{}, err
	}
	if !a.Enabled {
		return account{}, errDisabled
	}
	return a, nil
}

// Only one login, refresh or logout may consume a given session version.
func (h *handler) advance(ctx context.Context, a account, action, trace string) error {
	return h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&account{}).
			Where("id = ? AND enabled = ? AND session_version = ?", a.ID, true, a.SessionVersion).
			Update("session_version", a.SessionVersion+1)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errInvalid
		}
		return tx.Create(&foundation.AuditLog{
			ActorType: "admin", ActorID: a.ID, ObjectType: "admin", ObjectID: a.ID,
			Action: action, TraceID: trace,
		}).Error
	})
}

func (h *handler) rotate(ctx context.Context, a account, action, trace string) (TokenPair, error) {
	now := time.Now()
	sign := func(kind string, ttl time.Duration) (string, error) {
		c := claims{
			AdminID: a.ID, Version: a.SessionVersion + 1, Type: kind,
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer:    issuer,
				IssuedAt:  jwt.NewNumericDate(now),
				ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
			},
		}
		return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(h.key)
	}
	access, err := sign(accessToken, 2*time.Hour)
	if err != nil {
		return TokenPair{}, err
	}
	refresh, err := sign(refreshToken, 30*24*time.Hour)
	if err != nil {
		return TokenPair{}, err
	}
	if err := h.advance(ctx, a, action, trace); err != nil {
		return TokenPair{}, err
	}
	return TokenPair{AccessToken: access, RefreshToken: refresh}, nil
}

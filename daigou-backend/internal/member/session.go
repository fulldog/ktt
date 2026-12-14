package member

import (
	"context"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

const (
	issuer       = "daigou-user"
	accessToken  = "access"
	refreshToken = "refresh"
)

var errInvalid = errors.New("invalid user session")

type claims struct {
	jwt.RegisteredClaims
	UserID  uint64 `json:"user_id"`
	Version uint64 `json:"session_version"`
	Type    string `json:"type"`
}

type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func (h *handler) parse(raw, kind string) (claims, error) {
	var c claims
	_, err := jwt.ParseWithClaims(raw, &c, func(*jwt.Token) (any, error) {
		return h.key, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(issuer), jwt.WithExpirationRequired())
	if err != nil || c.Type != kind || c.UserID == 0 || c.Version == 0 {
		return claims{}, errInvalid
	}
	return c, nil
}

func (h *handler) sign(id, version uint64) (TokenPair, error) {
	now := time.Now()
	sign := func(kind string, ttl time.Duration) (string, error) {
		c := claims{
			UserID: id, Version: version, Type: kind,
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
	return TokenPair{AccessToken: access, RefreshToken: refresh}, nil
}

func audit(tx *gorm.DB, id uint64, action, trace string) error {
	return tx.Create(&foundation.AuditLog{
		ActorType: "user", ActorID: id, ObjectType: "user", ObjectID: id,
		Action: action, TraceID: trace,
	}).Error
}

func (h *handler) loginSession(ctx context.Context, openID, trace string) (TokenPair, error) {
	var pair TokenPair
	err := h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The unique index serializes first and repeat logins. Only change the
		// session on conflict; never overwrite a profile or a role assignment.
		conflict := clause.OnConflict{
			Columns: []clause.Column{{Name: "openid"}},
			DoUpdates: clause.Assignments(map[string]any{
				"session_version": gorm.Expr("session_version + 1"),
				"updated_at":      tx.NowFunc(),
			}),
		}
		if err := tx.Clauses(conflict).Create(&User{OpenID: openID, SessionVersion: 1}).Error; err != nil {
			return err
		}
		var u User
		if err := tx.Select("id", "session_version").Where("openid = ?", openID).Take(&u).Error; err != nil {
			return err
		}
		var err error
		pair, err = h.sign(u.ID, u.SessionVersion)
		if err != nil {
			return err
		}
		return audit(tx, u.ID, "user.login", trace)
	})
	return pair, err
}

func (h *handler) refreshSession(ctx context.Context, raw, trace string) (TokenPair, error) {
	c, err := h.parse(raw, refreshToken)
	if err != nil {
		return TokenPair{}, err
	}
	pair, err := h.sign(c.UserID, c.Version+1)
	if err != nil {
		return TokenPair{}, err
	}
	err = h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&User{}).Where("id = ? AND session_version = ?", c.UserID, c.Version).
			Update("session_version", c.Version+1)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errInvalid
		}
		return audit(tx, c.UserID, "user.refresh", trace)
	})
	return pair, err
}

func currentUser(db *gorm.DB, id, version uint64) (User, error) {
	var u User
	err := db.Omit("OpenID").Where("id = ? AND session_version = ?", id, version).Take(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return User{}, errInvalid
	}
	return u, err
}

func (h *handler) update(ctx context.Context, u User, fields map[string]any, action, trace string) (Profile, error) {
	var profile Profile
	err := h.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The session may have rotated while WeChat was processing a phone code.
		err := tx.Model(&User{}).Where("id = ? AND session_version = ?", u.ID, u.SessionVersion).
			Updates(fields).Error
		if err != nil {
			return err
		}
		// Re-read instead of assuming RowsAffected == 0 means a stale session:
		// a no-op update on MySQL can also report zero.
		latest, err := currentUser(tx, u.ID, u.SessionVersion)
		if err != nil {
			return err
		}
		profile = latest.Profile()
		return audit(tx, u.ID, action, trace)
	})
	return profile, err
}

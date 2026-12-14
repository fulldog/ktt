// Package member implements mini-program sign-in and self-service profiles.
package member

import "time"

// User stores the WeChat identity. Use Profile for API responses.
type User struct {
	ID uint64 `gorm:"primaryKey"`
	// Match foundation.Key's binary comparison on MySQL while keeping a string API.
	OpenID         string `gorm:"column:openid;type:varbinary(128);not null;uniqueIndex" json:"-"`
	Nickname       string `gorm:"size:64;not null"`
	AvatarURL      string `gorm:"size:1024;not null"`
	Phone          string `gorm:"size:32;not null" json:"-"`
	IsLeader       bool   `gorm:"not null;default:false"`
	Blacklisted    bool   `gorm:"not null;default:false" json:"-"`
	Points         int64  `gorm:"not null;default:0" json:"-"`
	Growth         int64  `gorm:"not null;default:0" json:"-"`
	SessionVersion uint64 `gorm:"not null;default:0" json:"-"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (User) TableName() string { return "t_user" }

// Profile is the public projection shared with the back office.
type Profile struct {
	ID        uint64 `json:"id"`
	Nickname  string `json:"nickname"`
	AvatarURL string `json:"avatar_url"`
	Phone     string `json:"phone"`
	IsLeader  bool   `json:"is_leader"`
}

func (u User) Profile() Profile {
	phone := ""
	switch {
	case len(u.Phone) >= 11:
		phone = u.Phone[:3] + "****" + u.Phone[len(u.Phone)-4:]
	case u.Phone != "":
		phone = "****"
	}
	return Profile{
		ID: u.ID, Nickname: u.Nickname, AvatarURL: u.AvatarURL,
		Phone: phone, IsLeader: u.IsLeader,
	}
}

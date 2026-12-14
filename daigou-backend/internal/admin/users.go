package admin

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type LeaderRequest struct {
	IsLeader    *bool    `json:"is_leader,omitempty"`
	Blacklisted *bool    `json:"blacklisted,omitempty"`
	Labels      []string `json:"labels" maxItems:"32"`
}

type UserView struct {
	member.Profile
	Blacklisted bool     `json:"blacklisted"`
	Labels      []string `json:"labels"`
}

func userViews(db *gorm.DB, users []member.User) ([]UserView, error) {
	list := make([]UserView, len(users))
	if len(users) == 0 {
		return list, nil
	}
	ids := make([]uint64, len(users))
	byID := make(map[uint64]*UserView, len(users))
	for i, u := range users {
		list[i] = UserView{Profile: u.Profile(), Blacklisted: u.Blacklisted, Labels: []string{}}
		ids[i], byID[u.ID] = u.ID, &list[i]
	}
	var rows []struct {
		UserID uint64
		Name   string
	}
	if err := labelMemberships(db).Select("user_id, l.name").
		Where("user_id IN ?", ids).Order("l.name").Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		view := byID[row.UserID]
		view.Labels = append(view.Labels, row.Name)
	}
	return list, nil
}

func loadUser(db *gorm.DB, id uint64, lock bool) (UserView, error) {
	var u member.User
	query := db.Omit("OpenID", "SessionVersion")
	if lock {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := query.Take(&u, id).Error; err != nil {
		return UserView{}, err
	}
	views, err := userViews(db, []member.User{u})
	if err != nil {
		return UserView{}, err
	}
	return views[0], nil
}

func validLabel(name string) bool {
	return name != "" && utf8.ValidString(name) && utf8.RuneCountInString(name) <= 64
}

// @Summary A67 小程序用户列表
// @Tags 后台用户
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Param label query string false "标签名，精确匹配"
// @Param blacklisted query bool false "是否限制新增交易"
// @Param is_leader query bool false "是否团长"
// @Success 200 {object} AuthResponse{data=Page{list=[]UserView}}
// @Failure 400,401,403,500 {object} AuthResponse
// @Router /admin/v1/users [get]
func listUsers(c *gin.Context, db *gorm.DB) (any, error) {
	var page Page
	err := db.Transaction(func(tx *gorm.DB) error {
		query := tx.Model(&member.User{}).Omit("OpenID", "SessionVersion")
		for key, values := range c.Request.URL.Query() {
			if len(values) != 1 {
				return errInput
			}
			switch key {
			case "page", "page_size":
				continue
			case "blacklisted", "is_leader":
				value, err := strconv.ParseBool(values[0])
				if err != nil {
					return errInput
				}
				query = query.Where(map[string]any{key: value})
			case "label":
				name := strings.TrimSpace(values[0])
				if !validLabel(name) {
					return errInput
				}
				query = query.Where("id IN (?)", labelMemberships(tx).Select("user_id").Where("l.name = ?", name))
			default:
				return errInput
			}
		}
		var users []member.User
		var err error
		page, err = paginate(c, query, &users)
		if err != nil {
			return err
		}
		page.List, err = userViews(tx, users)
		return err
	})
	return page, err
}

// @Summary A68 小程序用户详情
// @Tags 后台用户
// @Security AdminBearer
// @Produce json
// @Param id path int true "用户 ID"
// @Success 200 {object} AuthResponse{data=UserView}
// @Failure 400,401,403,404,500 {object} AuthResponse
// @Router /admin/v1/users/{id} [get]
func getUser(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := pathID(c)
	if err != nil {
		return nil, err
	}
	var view UserView
	err = db.Transaction(func(tx *gorm.DB) error {
		var err error
		view, err = loadUser(tx, id, false)
		return err
	})
	return view, err
}

func (r *LeaderRequest) decode(c *gin.Context) bool {
	// Match exact JSON keys and reject explicit null even in mixed updates.
	var fields map[string]json.RawMessage
	if !request.Decode(c, &fields) || len(fields) == 0 {
		return false
	}
	allowed := map[string]any{"is_leader": &r.IsLeader, "blacklisted": &r.Blacklisted, "labels": &r.Labels}
	for key, value := range fields {
		dst, ok := allowed[key]
		if !ok || string(value) == "null" || json.Unmarshal(value, dst) != nil {
			return false
		}
	}
	if len(r.Labels) > 32 {
		return false
	}
	for i, name := range r.Labels {
		r.Labels[i] = strings.TrimSpace(name)
		if !validLabel(r.Labels[i]) {
			return false
		}
	}
	slices.Sort(r.Labels)
	return len(slices.Compact(r.Labels)) == len(r.Labels)
}

// @Summary A69 调整用户标签、黑名单及团长身份
// @Description 撤销团长身份同时停用所有商品点位授权；恢复身份后需重新授权。
// @Tags 后台用户
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "用户 ID"
// @Param body body LeaderRequest true "至少提供一项，未传字段不变。labels 全量替换，空数组清空，最多 32 个不重复的标签名，每个最多 64 字。"
// @Success 200 {object} AuthResponse{data=UserView}
// @Failure 400,401,403,404,409,500 {object} AuthResponse
// @Router /admin/v1/users/{id} [put]
func setLeader(c *gin.Context, db *gorm.DB) (any, error) {
	var req LeaderRequest
	id, err := pathID(c)
	if err != nil || !req.decode(c) {
		return nil, errInput
	}
	var view UserView
	err = db.Transaction(func(tx *gorm.DB) error {
		var err error
		view, err = loadUser(tx, id, true)
		if err != nil {
			return err
		}
		changes := make(map[string]any)
		// The user row is already locked, in the same order as A124.
		// Explicit revocation also clears stray grants left by older clients.
		if req.IsLeader != nil && !*req.IsLeader {
			res := tx.Model(&group.LeaderScope{}).Where("user_id = ? AND enabled = ?", id, true).
				Update("enabled", false)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected > 0 {
				if err := audit(c, tx, "leader_scope", id, "leader_scope.revoke", strconv.FormatInt(res.RowsAffected, 10), "0"); err != nil {
					return err
				}
			}
		}
		if req.IsLeader != nil && view.IsLeader != *req.IsLeader {
			if err := audit(c, tx, "user", id, "user.leader", strconv.FormatBool(view.IsLeader), strconv.FormatBool(*req.IsLeader)); err != nil {
				return err
			}
			view.IsLeader = *req.IsLeader
			changes["is_leader"] = view.IsLeader
		}
		if req.Blacklisted != nil && view.Blacklisted != *req.Blacklisted {
			if err := audit(c, tx, "user", id, "user.blacklist", strconv.FormatBool(view.Blacklisted), strconv.FormatBool(*req.Blacklisted)); err != nil {
				return err
			}
			view.Blacklisted = *req.Blacklisted
			changes["blacklisted"] = view.Blacklisted
		}
		if len(changes) > 0 {
			if err := tx.Model(&member.User{}).Where("id = ?", id).Updates(changes).Error; err != nil {
				return err
			}
		}
		if req.Labels != nil && !slices.Equal(view.Labels, req.Labels) {
			if err := replaceLabels(tx, id, req.Labels); err != nil {
				return err
			}
			before, err := json.Marshal(view.Labels)
			if err != nil {
				return err
			}
			after, err := json.Marshal(req.Labels)
			if err != nil {
				return err
			}
			if err := audit(c, tx, "user", id, "user.labels", string(before), string(after)); err != nil {
				return err
			}
			view.Labels = req.Labels
		}
		return nil
	})
	return view, err
}

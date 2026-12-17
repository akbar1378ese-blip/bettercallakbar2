package service

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/common"
)

const apiTokenPrefix = "vpnui_"

// ApiTokenService issues and verifies bearer tokens for the client API.
// Stateless, like the other services: every method opens its own DB handle.
type ApiTokenService struct{}

// ApiTokenView is the redacted, listable form of a token. It never carries the
// hash or the plaintext.
type ApiTokenView struct {
	Id         int        `json:"id"`
	UserId     int        `json:"userId"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Last4      string     `json:"last4"`
	Enabled    bool       `json:"enabled"`
	Expired    bool       `json:"expired"`
	ExpiresAt  *time.Time `json:"expiresAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	CreatedAt  time.Time  `json:"createdAt"`
}

// ApiTokenCreated is the one-time response of Create: it carries the plaintext
// token and nothing else in the codebase ever returns it again.
type ApiTokenCreated struct {
	ApiTokenView
	Token string `json:"token"`
}

func apiTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func apiTokenView(t *model.ApiToken) ApiTokenView {
	view := ApiTokenView{
		Id: t.Id, UserId: t.UserId, Name: t.Name, Prefix: t.Prefix, Last4: t.Last4,
		Enabled: t.Enabled, ExpiresAt: t.ExpiresAt, LastUsedAt: t.LastUsedAt, CreatedAt: t.CreatedAt,
	}
	if t.ExpiresAt != nil && !t.ExpiresAt.After(time.Now()) {
		view.Expired = true
	}
	return view
}

// List returns the caller's tokens, newest first. A super admin sees every
// token in the panel so a shared deployment does not hide a colleague's key.
func (s *ApiTokenService) List(userId int, all bool) ([]ApiTokenView, error) {
	db := database.GetDB()
	if db == nil {
		return nil, common.NewError("database unavailable")
	}
	query := db.Model(&model.ApiToken{}).Order("id DESC")
	if !all {
		query = query.Where("user_id = ?", userId)
	}
	var rows []model.ApiToken
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]ApiTokenView, 0, len(rows))
	for i := range rows {
		out = append(out, apiTokenView(&rows[i]))
	}
	return out, nil
}

// Create mints a new token for userId and returns its plaintext exactly once.
func (s *ApiTokenService) Create(userId int, name string, expiresAt *time.Time) (*ApiTokenCreated, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, common.NewError("token name is required")
	}
	if len(name) > 100 {
		return nil, common.NewError("token name is too long")
	}
	if expiresAt != nil && !expiresAt.After(time.Now()) {
		return nil, common.NewError("expiry must be in the future")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	token := apiTokenPrefix + hex.EncodeToString(raw)
	row := &model.ApiToken{
		UserId:    userId,
		Name:      name,
		TokenHash: apiTokenHash(token),
		Prefix:    token[:len(apiTokenPrefix)+6],
		Last4:     token[len(token)-4:],
		Enabled:   true,
		ExpiresAt: expiresAt,
	}
	if err := database.GetDB().Create(row).Error; err != nil {
		return nil, err
	}
	return &ApiTokenCreated{ApiTokenView: apiTokenView(row), Token: token}, nil
}

// ownedToken loads a token the caller may manage. A super admin may manage any
// token; everyone else only their own.
func (s *ApiTokenService) ownedToken(id, userId int, all bool) (*model.ApiToken, error) {
	if id <= 0 {
		return nil, common.NewError("invalid token id")
	}
	var row model.ApiToken
	query := database.GetDB().Where("id = ?", id)
	if !all {
		query = query.Where("user_id = ?", userId)
	}
	if err := query.First(&row).Error; err != nil {
		return nil, common.NewError("token not found")
	}
	return &row, nil
}

// SetEnabled switches a token on or off.
func (s *ApiTokenService) SetEnabled(userId, id int, all bool, enabled bool) error {
	row, err := s.ownedToken(id, userId, all)
	if err != nil {
		return err
	}
	return database.GetDB().Model(&model.ApiToken{}).Where("id = ?", row.Id).
		UpdateColumn("enabled", enabled).Error
}

// Delete revokes a token permanently.
func (s *ApiTokenService) Delete(userId, id int, all bool) error {
	row, err := s.ownedToken(id, userId, all)
	if err != nil {
		return err
	}
	return database.GetDB().Where("id = ?", row.Id).Delete(&model.ApiToken{}).Error
}

// Authenticate resolves a bearer token to its owner. A disabled or expired
// token, or an owner that has since been disabled or deleted, is rejected.
func (s *ApiTokenService) Authenticate(token string) (*model.User, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, common.NewError("invalid API token")
	}
	db := database.GetDB()
	if db == nil {
		return nil, common.NewError("database unavailable")
	}
	hash := apiTokenHash(token)
	var row model.ApiToken
	if err := db.Where("token_hash = ?", hash).First(&row).Error; err != nil {
		return nil, common.NewError("invalid API token")
	}
	// Defence in depth: the lookup was by hash, but compare in constant time too.
	if subtle.ConstantTimeCompare([]byte(row.TokenHash), []byte(hash)) != 1 {
		return nil, common.NewError("invalid API token")
	}
	if !row.Enabled {
		return nil, common.NewError("API token is disabled")
	}
	now := time.Now()
	if row.ExpiresAt != nil && !row.ExpiresAt.After(now) {
		return nil, common.NewError("API token has expired")
	}
	var user model.User
	if err := db.Where("id = ?", row.UserId).First(&user).Error; err != nil {
		return nil, common.NewError("API token owner no longer exists")
	}
	if !user.Enable {
		return nil, common.NewError("API token owner is disabled")
	}
	// Best-effort last-used stamp, throttled to avoid a write on every call.
	if row.LastUsedAt == nil || now.Sub(*row.LastUsedAt) > time.Minute {
		_ = db.Model(&model.ApiToken{}).Where("id = ?", row.Id).
			UpdateColumn("last_used_at", now).Error
	}
	return &user, nil
}

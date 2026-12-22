package model

import (
	"crypto/rand"
	"errors"
	"regexp"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Fork (抹茶公益站): the public number of an account ("au_…"). The desk-pets
// service knows an account by this number only: tickets for it carry the
// number instead of the user id, so its database cannot be matched to site
// accounts. The number is random, made on first use and never changes.

const (
	matchaPublicIdPrefix = "au_"
	matchaIdAlphabet     = "abcdefghijklmnopqrstuvwxyz234567"

	MatchaAccountActive   = "active"
	MatchaAccountDisabled = "disabled"
	MatchaAccountDeleted  = "deleted"
	MatchaAccountUnknown  = "unknown"
)

var matchaPublicIdPattern = regexp.MustCompile(`^au_[a-z2-7]{16}$`)

// MatchaPublicId maps one account to its public number. The two frozen flags
// belong to tipping (docs/matcha/wallet-tip.md) and are set by administrators.
type MatchaPublicId struct {
	UserId           int    `gorm:"primaryKey;autoIncrement:false"`
	PublicId         string `gorm:"type:varchar(32);not null;uniqueIndex"`
	TipSendFrozen    bool
	TipReceiveFrozen bool
	CreatedAt        int64
}

func (MatchaPublicId) TableName() string {
	return "matcha_public_ids"
}

// ValidMatchaPublicId reports whether id has the form of a public number.
func ValidMatchaPublicId(id string) bool {
	return matchaPublicIdPattern.MatchString(id)
}

// newMatchaId returns prefix followed by n random characters of a-z2-7.
func newMatchaId(prefix string, n int) (string, error) {
	random := make([]byte, n)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	for i, b := range random {
		random[i] = matchaIdAlphabet[b&31]
	}
	return prefix + string(random), nil
}

func findMatchaPublicId(tx *gorm.DB, userId int) (*MatchaPublicId, error) {
	var rows []MatchaPublicId
	if err := tx.Where("user_id = ?", userId).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// EnsureMatchaPublicId returns the account's public number, creating it on
// first use. Of several concurrent first uses one insert wins and all return
// that number. Do not call it inside a transaction: MySQL would keep reading
// the snapshot from before the winning insert.
func EnsureMatchaPublicId(userId int) (string, error) {
	if userId <= 0 {
		return "", errors.New("invalid user id")
	}
	// The second round only runs if the random number was already taken.
	for range 2 {
		row, err := findMatchaPublicId(DB, userId)
		if err != nil {
			return "", err
		}
		if row != nil {
			return row.PublicId, nil
		}
		publicId, err := newMatchaId(matchaPublicIdPrefix, 16)
		if err != nil {
			return "", err
		}
		created := MatchaPublicId{UserId: userId, PublicId: publicId, CreatedAt: common.GetTimestamp()}
		if err := DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&created).Error; err != nil {
			return "", err
		}
	}
	row, err := findMatchaPublicId(DB, userId)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", errors.New("public id not created")
	}
	return row.PublicId, nil
}

// MatchaAccountStates tells for each public number whether its account is
// active, disabled, deleted or unknown, and nothing else about it.
func MatchaAccountStates(publicIds []string) (map[string]string, error) {
	states := make(map[string]string, len(publicIds))
	for _, id := range publicIds {
		states[id] = MatchaAccountUnknown
	}
	var rows []MatchaPublicId
	if err := DB.Select("user_id", "public_id").Where("public_id IN ?", publicIds).Find(&rows).Error; err != nil {
		return nil, err
	}
	userIds := make([]int, 0, len(rows))
	for _, row := range rows {
		userIds = append(userIds, row.UserId)
	}
	var users []User
	if len(userIds) > 0 {
		if err := DB.Unscoped().Select("id", "status", "deleted_at").Where("id IN ?", userIds).Find(&users).Error; err != nil {
			return nil, err
		}
	}
	byId := make(map[int]User, len(users))
	for _, user := range users {
		byId[user.Id] = user
	}
	for _, row := range rows {
		user, exists := byId[row.UserId]
		switch {
		case !exists || user.DeletedAt.Valid:
			states[row.PublicId] = MatchaAccountDeleted
		case user.Status == common.UserStatusEnabled:
			states[row.PublicId] = MatchaAccountActive
		default:
			states[row.PublicId] = MatchaAccountDisabled
		}
	}
	return states, nil
}

package db

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tomiwebpro/stealthscale/hscontrol/types"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

const minWebPasswordLength = 8

var (
	errWebUsernameEmpty   = errors.New("username must not be empty")
	errWebPasswordTooShort = errors.New("password must be at least 8 characters")
)

// HasWebCredentials reports whether any WebUI login identity exists.
func (hsdb *HSDatabase) HasWebCredentials() (bool, error) {
	var count int64
	if err := hsdb.DB.Model(&types.WebCredential{}).Count(&count).Error; err != nil {
		return false, fmt.Errorf("counting web credentials: %w", err)
	}

	return count > 0, nil
}

// CreateWebCredential validates inputs, bcrypt-hashes the password, and inserts
// a new WebUI login identity.
func (hsdb *HSDatabase) CreateWebCredential(
	username, password string,
) (*types.WebCredential, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, errWebUsernameEmpty
	}

	if len(password) < minWebPasswordLength {
		return nil, errWebPasswordTooShort
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hashing web password: %w", err)
	}

	cred := &types.WebCredential{
		Username:     username,
		PasswordHash: hash,
		CreatedAt:    time.Now().UTC(),
	}

	if err := hsdb.DB.Create(cred).Error; err != nil {
		return nil, fmt.Errorf("creating web credential: %w", err)
	}

	return cred, nil
}

// GetWebCredential fetches the WebUI login identity for username.
func (hsdb *HSDatabase) GetWebCredential(username string) (*types.WebCredential, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, gorm.ErrRecordNotFound
	}

	var cred types.WebCredential
	if err := hsdb.DB.First(&cred, "username = ?", username).Error; err != nil {
		return nil, err
	}

	return &cred, nil
}

// ValidateWebLogin reports whether username and password match a stored WebUI
// login identity. Missing users and wrong passwords both return (false, nil).
func (hsdb *HSDatabase) ValidateWebLogin(username, password string) (bool, error) {
	cred, err := hsdb.GetWebCredential(username)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}

		return false, err
	}

	if err := bcrypt.CompareHashAndPassword(cred.PasswordHash, []byte(password)); err != nil {
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

// SetWebCredentialPassword replaces the bcrypt password hash for username,
// invalidating all existing stateless session cookies signed with the old hash.
func (hsdb *HSDatabase) SetWebCredentialPassword(username, password string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return errWebUsernameEmpty
	}

	if len(password) < minWebPasswordLength {
		return errWebPasswordTooShort
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hashing web password: %w", err)
	}

	res := hsdb.DB.Model(&types.WebCredential{}).
		Where("username = ?", username).
		Update("password_hash", hash)
	if res.Error != nil {
		return fmt.Errorf("updating web credential password: %w", res.Error)
	}

	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}

	return nil
}

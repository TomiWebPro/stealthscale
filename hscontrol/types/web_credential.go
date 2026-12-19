package types

import "time"

// WebCredential stores a WebUI login identity (username and bcrypt password hash).
// Sessions are stateless HMAC cookies keyed by PasswordHash, so rotating the
// password immediately invalidates all existing sessions without a session table.
type WebCredential struct {
	ID           uint64    `gorm:"primary_key"`
	Username     string    `gorm:"uniqueIndex"`
	PasswordHash []byte
	CreatedAt    time.Time
}

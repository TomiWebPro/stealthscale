package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebCredentials(t *testing.T) {
	db, err := newSQLiteTestDB()
	require.NoError(t, err)

	has, err := db.HasWebCredentials()
	require.NoError(t, err)
	assert.False(t, has)

	// Validation rejects empty username and short passwords.
	_, err = db.CreateWebCredential("   ", "strongpassword")
	require.Error(t, err)
	_, err = db.CreateWebCredential("admin", "short")
	require.Error(t, err)

	// Create valid credential.
	cred, err := db.CreateWebCredential("admin", "initial-password")
	require.NoError(t, err)
	assert.Equal(t, "admin", cred.Username)
	assert.NotEmpty(t, cred.PasswordHash)
	assert.NotEqual(t, "initial-password", string(cred.PasswordHash))

	has, err = db.HasWebCredentials()
	require.NoError(t, err)
	assert.True(t, has)

	// Duplicate username fails.
	_, err = db.CreateWebCredential("admin", "another-password")
	require.Error(t, err)

	// Lookup and login validation.
	got, err := db.GetWebCredential("admin")
	require.NoError(t, err)
	assert.Equal(t, cred.ID, got.ID)

	ok, err := db.ValidateWebLogin("admin", "initial-password")
	require.NoError(t, err)
	assert.True(t, ok)

	ok, err = db.ValidateWebLogin("admin", "wrong-password")
	require.NoError(t, err)
	assert.False(t, ok)

	ok, err = db.ValidateWebLogin("nonexistent", "initial-password")
	require.NoError(t, err)
	assert.False(t, ok)

	// Password rotation updates hash and rejects short / unknown updates.
	err = db.SetWebCredentialPassword("admin", "short")
	require.Error(t, err)
	err = db.SetWebCredentialPassword("missing", "rotated-password")
	require.Error(t, err)

	err = db.SetWebCredentialPassword("admin", "rotated-password")
	require.NoError(t, err)

	ok, err = db.ValidateWebLogin("admin", "initial-password")
	require.NoError(t, err)
	assert.False(t, ok)

	ok, err = db.ValidateWebLogin("admin", "rotated-password")
	require.NoError(t, err)
	assert.True(t, ok)
}

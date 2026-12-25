package config

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func clearEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if key, value, _ := strings.Cut(kv, "="); strings.HasPrefix(key, "NEXUS_") {
			t.Setenv(key, value) // restores it after the test
			os.Unsetenv(key)
		}
	}
}

func TestDefaults(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:8080", cfg.ServerAddr(), "not reachable from outside by default")
	assert.Equal(t, "http://localhost:8080", cfg.PublicURL)
	assert.Equal(t, "docker", cfg.Provider)
	assert.Equal(t, 24*time.Hour, cfg.SessionTTL)
	assert.Empty(t, cfg.AllowedUsers)
}

func TestValuesFromTheEnvironment(t *testing.T) {
	clearEnv(t)
	t.Setenv("NEXUS_SERVER_PORT", "9000")
	t.Setenv("NEXUS_SESSION_TTL", "2h")
	t.Setenv("NEXUS_ALLOWED_USERS", "github:Alice=owner, gitlab:bob")
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "http://localhost:9000", cfg.PublicURL)
	assert.Equal(t, 2*time.Hour, cfg.SessionTTL)
	assert.Equal(t, map[string]string{"github:alice": "owner", "gitlab:bob": "developer"}, cfg.AllowedUsers)
}

func TestMistakesAreReported(t *testing.T) {
	for key, value := range map[string]string{
		"NEXUS_SERVER_PORT":   "eighty",
		"NEXUS_SESSION_TTL":   "soon",
		"NEXUS_PROVIDER":      "cloud",
		"NEXUS_ADMIN_KEY":     "short",
		"NEXUS_ALLOWED_USERS": "alice=owner",
		"NEXUS_RUNNER_URL":    "http://runner:8081", // token missing
		"NEXUS_PROXY_URL":     "http://proxy:8082",  // token missing
		"NEXUS_FRONTEND_URL":  "dashboard",
	} {
		t.Run(key, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(key, value)
			_, err := Load()
			assert.ErrorContains(t, err, strings.TrimSuffix(key, "_URL"))
		})
	}
}

func TestParseUsersRejectsUnknownRoles(t *testing.T) {
	_, err := ParseUsers("github:alice=king")
	assert.Error(t, err)
}

func TestAdminKeyNeedsItsPrefix(t *testing.T) {
	clearEnv(t)
	t.Setenv("NEXUS_ADMIN_KEY", "0123456789012345678901234567890")
	_, err := Load()
	assert.ErrorContains(t, err, "starting with nxo_", "the server would not recognize it as a key")
	t.Setenv("NEXUS_ADMIN_KEY", "nxo_0123456789012345678901234567")
	_, err = Load()
	assert.NoError(t, err)
}

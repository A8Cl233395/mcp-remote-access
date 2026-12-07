package agent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type PersistentConfig struct {
	UserKey            string `json:"user_key"`
	MachineID          string `json:"machine_id"`
	TempToken          string `json:"temp_token,omitempty"`
	TempTokenExpiresAt int64  `json:"temp_token_expires_at,omitempty"`
}

// IsTempTokenValid reports whether token is non-empty and has not expired yet.
func IsTempTokenValid(token string, expiresAt int64) bool {
	return strings.TrimSpace(token) != "" && expiresAt > time.Now().Unix()
}

var configPathOverride string

func ConfigFilePath() string {
	if configPathOverride != "" {
		return configPathOverride
	}
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "mcp-remoteaccess", "user-client.json")
}

// HasConfigFile returns true if a persistent configuration file already exists on disk.
func HasConfigFile() bool {
	_, err := os.Stat(ConfigFilePath())
	return err == nil
}

// RemoveConfigFile deletes the configuration file and its parent mcp-remoteaccess folder if empty.
func RemoveConfigFile() error {
	p := ConfigFilePath()
	_ = os.Remove(p)
	dir := filepath.Dir(p)
	if filepath.Base(dir) == "mcp-remoteaccess" {
		_ = os.Remove(dir)
	}
	return nil
}

func LoadPersistentConfig() PersistentConfig {
	var cfg PersistentConfig
	data, err := os.ReadFile(ConfigFilePath())
	fileExisted := err == nil
	if fileExisted {
		_ = json.Unmarshal(data, &cfg)
	}
	cleanedExpired := false
	if (cfg.TempToken != "" || cfg.TempTokenExpiresAt != 0) && !IsTempTokenValid(cfg.TempToken, cfg.TempTokenExpiresAt) {
		cfg.TempToken = ""
		cfg.TempTokenExpiresAt = 0
		cleanedExpired = true
	}
	if cfg.MachineID == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "node"
		}
		b := make([]byte, 3)
		_, _ = rand.Read(b)
		cfg.MachineID = host + "-" + hex.EncodeToString(b)
	}
	if fileExisted && cleanedExpired {
		_ = SavePersistentConfig(cfg)
	}
	return cfg
}

// RefreshPersistentTempTokenExpiry updates temp_token_expires_at in user-client.json
// only if the config file already exists and holds the same temporary token.
func RefreshPersistentTempTokenExpiry(token string, expiresAt int64) {
	token = strings.TrimSpace(token)
	if token == "" || expiresAt <= 0 || !HasConfigFile() {
		return
	}
	data, err := os.ReadFile(ConfigFilePath())
	if err != nil {
		return
	}
	var cfg PersistentConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return
	}
	if cfg.TempToken != token || cfg.TempTokenExpiresAt >= expiresAt {
		return
	}
	cfg.TempTokenExpiresAt = expiresAt
	_ = SavePersistentConfig(cfg)
}

// ClearPersistentTempToken clears only the temporary token slot in user-client.json
// without touching the fixed UserKey slot or creating a file if none exists.
func ClearPersistentTempToken() {
	if !HasConfigFile() {
		return
	}
	cfg := LoadPersistentConfig()
	if cfg.TempToken == "" && cfg.TempTokenExpiresAt == 0 {
		return
	}
	cfg.TempToken = ""
	cfg.TempTokenExpiresAt = 0
	_ = SavePersistentConfig(cfg)
}

func SavePersistentConfig(cfg PersistentConfig) error {
	p := ConfigFilePath()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0600)
}

package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenFreshUsesRandomAdminPasswordAndPersists(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if cfg.InitialAdminPass == "" || len(cfg.InitialAdminPass) != 12 {
		t.Fatalf("expected 12-char initial admin password, got len=%d", len(cfg.InitialAdminPass))
	}
	if !CheckPassword(cfg.AdminPass, cfg.InitialAdminPass, cfg.AdminSalt) {
		t.Fatal("admin hash does not match generated initial password")
	}
	hash := cfg.AdminPass
	pass := cfg.InitialAdminPass

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.InitialAdminPass != "" {
		t.Fatal("initial password must only be exposed on generation")
	}
	if reopened.AdminPass != hash || !CheckPassword(reopened.AdminPass, pass, reopened.AdminSalt) {
		t.Fatal("generated admin credential did not persist")
	}
}

func TestOpenLegacyConfigWithoutAdminHashResetsToRandomAndPersists(t *testing.T) {
	dir := t.TempDir()
	legacy := map[string]any{
		"admin_user":  "admin",
		"admin_salt":  "legacy-salt",
		"listen_port": 7890,
		"auth_user":   "flapp",
		"sub_ua":      "mihomo/1.19.0",
		"api_prefix":  "/api/v1",
		"health_mins": 10,
		"log_level":   "info",
		"api_addr":    "127.0.0.1:19090",
	}
	b, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Open(dir)
	if err != nil {
		t.Fatalf("Open legacy: %v", err)
	}
	if cfg.InitialAdminPass == "" || len(cfg.InitialAdminPass) != 12 {
		t.Fatalf("expected generated random admin password, got len=%d", len(cfg.InitialAdminPass))
	}
	if !CheckPassword(cfg.AdminPass, cfg.InitialAdminPass, cfg.AdminSalt) {
		t.Fatal("admin hash does not match generated password")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted["admin_hash"] != cfg.AdminPass || persisted["admin_salt"] != cfg.AdminSalt {
		t.Fatal("generated admin credential was not persisted")
	}
	pass := cfg.InitialAdminPass
	hash := cfg.AdminPass

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.InitialAdminPass != "" {
		t.Fatal("initial password must only be exposed on generation")
	}
	if reopened.AdminPass != hash || !CheckPassword(reopened.AdminPass, pass, reopened.AdminSalt) {
		t.Fatal("admin credential changed after reopen")
	}
}

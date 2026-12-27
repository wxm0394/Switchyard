package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func isolateFirstRunEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SWITCHYARD_DATA_DIR", dir)
	t.Setenv("GATEWAY_MASTER_KEY", "")
	t.Setenv("GATEWAY_MASTER_KEY_FILE", "")
	t.Setenv("GATEWAY_ADMIN_PASSWORD", "")
	t.Setenv("GATEWAY_ALLOW_NO_ADMIN_AUTH", "")
	return dir
}

func TestFirstRunGeneratesMasterKeyAndReloadsIt(t *testing.T) {
	dir := isolateFirstRunEnv(t)
	key, generated, err := loadOrGenerateMasterKey(0)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	if !generated || len(key) != 32 {
		t.Fatalf("generated=%v len=%d, want generated 32-byte key", generated, len(key))
	}
	info, err := os.Stat(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("master.key not persisted: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("master.key perm %o, want 600", perm)
	}
	again, generated, err := loadOrGenerateMasterKey(3)
	if err != nil || generated {
		t.Fatalf("second run generated=%v err=%v, want plain load", generated, err)
	}
	if string(again) != string(key) {
		t.Fatal("second run loaded a different key")
	}
}

func TestFirstRunRefusesToGenerateOverExistingProviderKeys(t *testing.T) {
	dir := isolateFirstRunEnv(t)
	if _, _, err := loadOrGenerateMasterKey(1); err == nil {
		t.Fatal("generated a master key over existing provider keys; they would be orphaned")
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key")); !os.IsNotExist(err) {
		t.Fatalf("master.key exists after refusal (stat err=%v)", err)
	}
}

func TestAdminPasswordGeneratedOnceAndReused(t *testing.T) {
	dir := isolateFirstRunEnv(t)
	pw, generated, err := resolveAdminPassword()
	if err != nil || !generated || len(pw) < 24 {
		t.Fatalf("pw len=%d generated=%v err=%v", len(pw), generated, err)
	}
	info, err := os.Stat(filepath.Join(dir, "admin-password.txt"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("admin-password.txt stat=%v err=%v", info, err)
	}
	again, generated, err := resolveAdminPassword()
	if err != nil || generated || again != pw {
		t.Fatalf("reuse: generated=%v err=%v same=%v", generated, err, again == pw)
	}
}

func TestEnvConfigurationIsNeverOverridden(t *testing.T) {
	dir := isolateFirstRunEnv(t)
	t.Setenv("GATEWAY_ADMIN_PASSWORD", "operator-chosen")
	pw, generated, err := resolveAdminPassword()
	if err != nil || generated || pw != "operator-chosen" {
		t.Fatalf("pw=%q generated=%v err=%v", pw, generated, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "admin-password.txt")); !os.IsNotExist(err) {
		t.Fatal("wrote admin-password.txt despite GATEWAY_ADMIN_PASSWORD")
	}
	t.Setenv("GATEWAY_MASTER_KEY", strings.Repeat("ab", 32))
	key, generated, err := loadOrGenerateMasterKey(5)
	if err != nil || generated || len(key) != 32 {
		t.Fatalf("env key: generated=%v err=%v", generated, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key")); !os.IsNotExist(err) {
		t.Fatal("wrote master.key despite GATEWAY_MASTER_KEY")
	}
}

func TestEmbeddedPlaceholderServesIndex(t *testing.T) {
	handler, ok := embeddedSPAHandler()
	if !ok {
		t.Fatal("embedded dist/index.html missing")
	}
	if handler == nil {
		t.Fatal("nil handler")
	}
}

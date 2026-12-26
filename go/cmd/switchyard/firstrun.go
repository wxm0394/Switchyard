package main

// First-run initialization for the single-binary distribution.
//
// Existing deployments configure everything through the environment
// (SWITCHYARD_DB_PATH, GATEWAY_MASTER_KEY_FILE, GATEWAY_ADMIN_PASSWORD,
// SWITCHYARD_HOST) and are completely unaffected: every default below
// only applies when the corresponding variable is unset.
//
// For a fresh install with no environment at all, the binary now:
//   - uses ~/.switchyard (or $SWITCHYARD_DATA_DIR) as its data dir,
//   - generates master.key there on first run — but ONLY when the
//     database holds no provider keys yet, so an existing encrypted
//     key can never be orphaned by a regenerated master key,
//   - generates an admin password, stores it 0600 next to the DB,
//     and prints it once so the operator can log in,
//   - binds 127.0.0.1 by default (set SWITCHYARD_HOST=0.0.0.0 to
//     expose it deliberately, e.g. inside a container).

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wxm0394/Switchyard/internal/crypto"
)

// dataDir resolves the directory holding the DB, master key and the
// generated admin password when paths are not configured explicitly.
func dataDir() string {
	if v := strings.TrimSpace(os.Getenv("SWITCHYARD_DATA_DIR")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ".switchyard"
	}
	return filepath.Join(home, ".switchyard")
}

func ensureDir(dir string) error {
	return os.MkdirAll(dir, 0o700)
}

// defaultDBPath is used only when neither SWITCHYARD_DB_PATH nor
// GATEWAY_DB_PATH is set.
func defaultDBPath() string {
	dir := dataDir()
	_ = ensureDir(dir)
	return filepath.Join(dir, "switchyard.db")
}

// masterKeyFilePath mirrors crypto.LoadMasterKey's resolution, with
// the data dir replacing the legacy /var/lib/railways default.
func masterKeyFilePath() string {
	if v := strings.TrimSpace(os.Getenv("GATEWAY_MASTER_KEY_FILE")); v != "" {
		return v
	}
	return filepath.Join(dataDir(), "master.key")
}

// loadOrGenerateMasterKey loads the master key, generating and
// persisting a fresh one on a genuine first run (no provider keys in
// the DB yet). With existing provider keys it preserves the original
// fail-loud behaviour: a regenerated key would orphan them.
func loadOrGenerateMasterKey(existingProviderKeys int) (key []byte, generated bool, err error) {
	// Point LoadMasterKey at the data-dir default when the operator
	// did not configure a path, so generation and later loads agree.
	if strings.TrimSpace(os.Getenv("GATEWAY_MASTER_KEY")) == "" &&
		strings.TrimSpace(os.Getenv("GATEWAY_MASTER_KEY_FILE")) == "" {
		_ = os.Setenv("GATEWAY_MASTER_KEY_FILE", masterKeyFilePath())
	}
	key, err = crypto.LoadMasterKey()
	if err == nil {
		return key, false, nil
	}
	if existingProviderKeys > 0 {
		return nil, false, err
	}
	if strings.TrimSpace(os.Getenv("GATEWAY_MASTER_KEY")) != "" {
		// An env key never fails to load; reaching here means the
		// file path is the problem, and generating would shadow the
		// operator's intent. Fail loud.
		return nil, false, err
	}
	path := masterKeyFilePath()
	if dirErr := ensureDir(filepath.Dir(path)); dirErr != nil {
		return nil, false, fmt.Errorf("switchyard: cannot create master key directory %s: %w", filepath.Dir(path), dirErr)
	}
	raw := make([]byte, 32)
	if _, randErr := rand.Read(raw); randErr != nil {
		return nil, false, fmt.Errorf("switchyard: generate master key: %w", randErr)
	}
	f, openErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if openErr != nil {
		// Lost a race with another first-run process: load theirs.
		if os.IsExist(openErr) {
			key, err = crypto.LoadMasterKey()
			return key, false, err
		}
		return nil, false, fmt.Errorf("switchyard: write master key file %s: %w", path, openErr)
	}
	if _, writeErr := f.WriteString(hex.EncodeToString(raw) + "\n"); writeErr != nil {
		_ = f.Close()
		return nil, false, fmt.Errorf("switchyard: write master key file %s: %w", path, writeErr)
	}
	if closeErr := f.Close(); closeErr != nil {
		return nil, false, fmt.Errorf("switchyard: write master key file %s: %w", path, closeErr)
	}
	key, err = crypto.LoadMasterKey()
	if err != nil {
		return nil, false, err
	}
	return key, true, nil
}

// resolveAdminPassword returns the configured admin password, or on
// first run generates one, persists it 0600 in the data dir and
// reports generated=true so main can print it exactly once. Later
// runs read the persisted password back.
func resolveAdminPassword() (password string, generated bool, err error) {
	if v := strings.TrimSpace(os.Getenv("GATEWAY_ADMIN_PASSWORD")); v != "" {
		return v, false, nil
	}
	if strings.ToLower(strings.TrimSpace(os.Getenv("GATEWAY_ALLOW_NO_ADMIN_AUTH"))) == "true" {
		return "", false, nil
	}
	path := filepath.Join(dataDir(), "admin-password.txt")
	if raw, readErr := os.ReadFile(path); readErr == nil {
		if v := strings.TrimSpace(string(raw)); v != "" {
			return v, false, nil
		}
	}
	if dirErr := ensureDir(dataDir()); dirErr != nil {
		return "", false, fmt.Errorf("switchyard: cannot create data dir %s: %w (set GATEWAY_ADMIN_PASSWORD instead)", dataDir(), dirErr)
	}
	raw := make([]byte, 18)
	if _, randErr := rand.Read(raw); randErr != nil {
		return "", false, fmt.Errorf("switchyard: generate admin password: %w", randErr)
	}
	password = hex.EncodeToString(raw)
	f, openErr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if openErr != nil {
		if os.IsExist(openErr) {
			// Another first-run process won; use its password.
			raw2, readErr := os.ReadFile(path)
			if readErr == nil && strings.TrimSpace(string(raw2)) != "" {
				return strings.TrimSpace(string(raw2)), false, nil
			}
		}
		return "", false, fmt.Errorf("switchyard: write admin password file %s: %w (set GATEWAY_ADMIN_PASSWORD instead)", path, openErr)
	}
	if _, writeErr := f.WriteString(password + "\n"); writeErr != nil {
		_ = f.Close()
		return "", false, fmt.Errorf("switchyard: write admin password file %s: %w", path, writeErr)
	}
	if closeErr := f.Close(); closeErr != nil {
		return "", false, fmt.Errorf("switchyard: write admin password file %s: %w", path, closeErr)
	}
	return password, true, nil
}

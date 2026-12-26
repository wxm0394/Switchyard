// Command switchyard runs the Go Switchyard gateway.
//
// Environment:
//
//	SWITCHYARD_PORT (default 3000), SWITCHYARD_HOST (default 127.0.0.1;
//	  set 0.0.0.0 to expose deliberately, e.g. in a container)
//	SWITCHYARD_DATA_DIR (default ~/.switchyard): holds the DB, master
//	  key and generated admin password when paths are not set explicitly
//	SWITCHYARD_DB_PATH or GATEWAY_DB_PATH (default <data dir>/switchyard.db;
//	  use :memory: only for smoke tests, never for production)
//	GATEWAY_MASTER_KEY (64-char hex, else SHA-256 of the string)
//	GATEWAY_MASTER_KEY_FILE (default <data dir>/master.key)
//	SWITCHYARD_ADAPTIVE_ROTATION (off|shadow|on, default off)
//	SWITCHYARD_ADAPTIVE_STATE_PATH (default adaptive_state.json next to the DB)
//	GATEWAY_ADMIN_PASSWORD, NODE_ENV, GATEWAY_ALLOW_NO_ADMIN_AUTH,
//	GATEWAY_ADMIN_ORIGINS (comma-separated), GATEWAY_ALLOWED_HOSTS
//	  (comma-separated)
//
// Master-key rule (see GO_API_CONTRACT.md §7): on a genuine first run
// (no provider keys in the DB yet) a master key is generated into the
// data dir. If the DB already contains provider keys but no master
// key can be loaded, startup FAILS loudly and never generates a new
// key, because that would orphan every existing encrypted provider
// key. Run with SWITCHYARD_ALLOW_NO_MASTER_KEY=1 only for a fresh,
// empty database with no migrated keys (the flag is refused when
// the DB already contains provider_keys rows).
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/gateway"
	"github.com/wxm0394/Switchyard/internal/kaggle"
	"github.com/wxm0394/Switchyard/internal/store"
)

func envOr(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func splitCSV(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := []string{}
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func main() {
	port := envOr("SWITCHYARD_PORT", "3000")
	host := envOr("SWITCHYARD_HOST", "127.0.0.1")
	dbPath := envOr("SWITCHYARD_DB_PATH", envOr("GATEWAY_DB_PATH", defaultDBPath()))

	var st store.Store
	if dbPath == ":memory:" {
		st = store.NewMemStore()
	} else {
		sqlite, err := store.OpenSQLite(dbPath)
		if err != nil {
			log.Fatalf("switchyard: open DB %s: %v", dbPath, err)
		}
		st = sqlite
	}
	existingKeys, _ := st.ListKeys()
	masterKey, masterKeyGenerated, err := loadOrGenerateMasterKey(len(existingKeys))
	if err != nil {
		if os.Getenv("SWITCHYARD_ALLOW_NO_MASTER_KEY") == "1" {
			// Refuse the no-master-key flag when migrated keys exist.
			if len(existingKeys) > 0 {
				log.Fatalf("switchyard: SWITCHYARD_ALLOW_NO_MASTER_KEY=1 refused: DB already contains %d provider keys", len(existingKeys))
			}
			log.Printf("WARNING: running without a master key (SWITCHYARD_ALLOW_NO_MASTER_KEY=1); provider keys cannot be decrypted or created")
			masterKey = nil
		} else {
			log.Fatalf("switchyard: %v", err)
		}
	}
	if masterKeyGenerated {
		log.Printf("switchyard: first run — generated master key at %s (back it up; losing it orphans stored provider keys)", masterKeyFilePath())
	}
	decrypt := func(enc string) (string, error) {
		if masterKey == nil {
			return "", fmt.Errorf("master key is not configured")
		}
		return crypto.Decrypt(masterKey, enc)
	}
	gw := gateway.New(st, gateway.Config{MasterKey: masterKey, Decrypt: decrypt})
	if stop := setupAdaptive(gw, dbPath, os.Getenv, log.Printf); stop != nil {
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			<-sigs
			stop() // one last save of the learned state
			os.Exit(0)
		}()
	}
	// Phase 5: Kaggle timer (built-in component, same process/DB as
	// the gateway, as in Node) and the startup auto-enroll scan.
	// The timer only starts when KAGGLE_REFRESH_ENABLED=true; the
	// auto-enroll scan runs once at startup, as Node does in its
	// listen callback.
	kaggleCfg := kaggle.ConfigFromEnv()
	gw.Kaggle = &kaggle.Refresher{
		Config: kaggleCfg,
		Store:  st,
		Issuer: &kaggle.HTTPIssuer{APIKey: os.Getenv("KAGGLE_API_KEY")},
		Decrypt: func(enc string) (string, error) {
			if masterKey == nil {
				return "", fmt.Errorf("master key is not configured")
			}
			return crypto.Decrypt(masterKey, enc)
		},
		Encrypt: func(raw string) (string, error) {
			if masterKey == nil {
				return "", fmt.Errorf("master key is not configured")
			}
			return crypto.Encrypt(masterKey, raw)
		},
		Mask: crypto.Mask,
	}
	gw.Kaggle.Start(context.Background())
	if os.Getenv("COOLDOWN_PROBE_DISABLED") != "1" {
		gw.StartCooldownProbeLoop(context.Background())
	}
	if enrolled := gw.AutoEnrollVerifiedRoutes(); len(enrolled) > 0 {
		log.Printf("[AUTO-ENROLL] startup enrolled %d route(s) into aliases", len(enrolled))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", gw.HandleModels)
	mux.HandleFunc("/api/v1/models", gw.HandleModels)
	mux.HandleFunc("/v1/chat/completions", gw.HandleChat)
	mux.HandleFunc("/api/v1/chat/completions", gw.HandleChat)
	mux.HandleFunc("/v1/messages", gw.HandleAnthropicMessages)
	mux.HandleFunc("/api/v1/messages", gw.HandleAnthropicMessages)
	mux.HandleFunc("/v1/messages/count_tokens", gw.HandleAnthropicCountTokens)
	mux.HandleFunc("/api/v1/messages/count_tokens", gw.HandleAnthropicCountTokens)
	mux.HandleFunc("/mcp", gw.HandleMCP)
	mux.HandleFunc("/api/mcp", gw.HandleMCP)
	adminPassword, adminPasswordGenerated, err := resolveAdminPassword()
	if err != nil {
		log.Fatalf("switchyard: %v", err)
	}
	if adminPasswordGenerated {
		log.Printf("switchyard: first run — admin password generated: %s (stored in %s; set GATEWAY_ADMIN_PASSWORD to override)", adminPassword, filepath.Join(dataDir(), "admin-password.txt"))
	}
	guard := gateway.AdminGuardConfig{
		Password:       adminPassword,
		Production:     os.Getenv("NODE_ENV") == "production",
		AllowNoAuth:    strings.ToLower(strings.TrimSpace(os.Getenv("GATEWAY_ALLOW_NO_ADMIN_AUTH"))) == "true",
		AllowedHosts:   splitCSV(os.Getenv("GATEWAY_ALLOWED_HOSTS")),
		AllowedOrigins: splitCSV(os.Getenv("GATEWAY_ADMIN_ORIGINS")),
	}
	gw.RegisterAdmin(mux, guard)
	mux.HandleFunc("/api/healthcheck", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"backend":"go"}`))
	})
	if staticDir := resolveStaticDir(); staticDir != "" {
		log.Printf("serving static UI from %s", staticDir)
		mux.Handle("/", spaFileHandler(staticDir))
	} else if handler, ok := embeddedSPAHandler(); ok {
		log.Printf("serving embedded static UI")
		mux.Handle("/", handler)
	}
	// Client CORS for /v1/* (admin CORS is handled in RegisterAdmin).
	addr := host + ":" + port
	log.Printf("switchyard listening on %s (db %s)", addr, dbPath)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("switchyard: %v", err)
	}
}

func resolveStaticDir() string {
	if v := strings.TrimSpace(os.Getenv("SWITCHYARD_STATIC_DIR")); v != "" {
		if info, err := os.Stat(v); err == nil && info.IsDir() {
			return v
		}
	}
	for _, candidate := range []string{"dist", "../dist", "/srv/switchyard/dist"} {
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate
		}
	}
	return ""
}

func spaFileHandler(staticDir string) http.Handler {
	fs := http.FileServer(http.Dir(staticDir))
	indexPath := filepath.Join(staticDir, "index.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(filepath.Clean(r.URL.Path), "/")
		if rel != "" && rel != "." {
			if info, err := os.Stat(filepath.Join(staticDir, rel)); err == nil && !info.IsDir() {
				fs.ServeHTTP(w, r)
				return
			}
		}
		http.ServeFile(w, r, indexPath)
	})
}

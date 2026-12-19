package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/wxm0394/Switchyard/internal/crypto"
	"github.com/wxm0394/Switchyard/internal/scheduler"
	"github.com/wxm0394/Switchyard/internal/store"
)

func TestDoctorEndpoint_QuickAndLiveProbe(t *testing.T) {
	masterKey := bytes.Repeat([]byte{0x42}, 32)
	dbPath := filepath.Join(t.TempDir(), "doctor_test.db")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	enc, _ := crypto.Encrypt(masterKey, "sk-doctor-upstream")
	_ = st.UpsertKey(scheduler.ProviderKey{
		ID: "k1", Name: "Primary", ProviderType: "openai-compatible",
		EncryptedKey: enc, KeyMask: "sk-d••••am", KeyState: "healthy", BaseURL: upstream.URL + "/v1",
	})
	_ = st.UpsertRoute(scheduler.Route{
		ID: "r1", Name: "primary-route", ProviderKeyID: "k1", ModelID: "coder-model",
		ProviderType: "openai-compatible", UpstreamModel: "coder-model", BaseURL: upstream.URL + "/v1",
		RouteState: "healthy", CircuitState: "closed", Enabled: true, MaxContext: 128000,
	})
	_ = st.UpsertAlias(store.Alias{
		Alias: "coder", TargetModels: []string{"coder-model"}, Mode: "failover",
	})
	_ = st.UpsertToken(store.ClientToken{
		ID: "tok-1", Name: "dev", Token: "sk-portal-doctor-test-1234", Active: true,
	})

	gw := New(st, Config{
		MasterKey: masterKey,
		Decrypt: func(s string) (string, error) {
			return crypto.Decrypt(masterKey, s)
		},
	})
	mux := http.NewServeMux()
	gw.RegisterAdmin(mux, AdminGuardConfig{AllowNoAuth: true})

	// 1. Quick mode (?probe=0)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/gateway/doctor", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/gateway/doctor failed: %d %s", rec.Code, rec.Body.String())
	}
	var rep doctorReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal doctor report: %v", err)
	}
	if !rep.OK || rep.Health != "healthy" || rep.Summary.Fail != 0 {
		t.Fatalf("expected healthy doctor report, got %+v", rep)
	}
	if rep.LiveProbe {
		t.Fatalf("expected live_probe=false in quick mode")
	}

	// 2. Live probe mode (?probe=1) reaches upstream test server
	recLive := httptest.NewRecorder()
	mux.ServeHTTP(recLive, httptest.NewRequest(http.MethodGet, "/api/gateway/doctor?probe=1", nil))
	if recLive.Code != http.StatusOK {
		t.Fatalf("GET /api/gateway/doctor?probe=1 failed: %d %s", recLive.Code, recLive.Body.String())
	}
	var liveRep doctorReport
	if err := json.Unmarshal(recLive.Body.Bytes(), &liveRep); err != nil {
		t.Fatalf("unmarshal live doctor report: %v", err)
	}
	if !liveRep.OK || !liveRep.LiveProbe {
		t.Fatalf("expected OK live doctor report, got %+v", liveRep)
	}
	foundProbePass := false
	for _, c := range liveRep.Checks {
		if c.Name == "fleet.upstream_probe" && c.Status == doctorPass {
			foundProbePass = true
		}
	}
	if !foundProbePass {
		t.Fatalf("expected fleet.upstream_probe=pass in live probe report: %+v", liveRep.Checks)
	}

	// 3. Corrupted encrypted key triggers security.master_key FAIL + unhealthy status
	wrongKey := bytes.Repeat([]byte{0x99}, 32)
	badEnc, _ := crypto.Encrypt(wrongKey, "sk-wrong-master-key")
	_ = st.UpsertKey(scheduler.ProviderKey{
		ID: "k-bad", Name: "Corrupted", ProviderType: "openai-compatible",
		EncryptedKey: badEnc, KeyMask: "bad", KeyState: "healthy",
	})
	recBad := httptest.NewRecorder()
	mux.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/api/gateway/doctor", nil))
	var badRep doctorReport
	_ = json.Unmarshal(recBad.Body.Bytes(), &badRep)
	if badRep.OK || badRep.Health != "unhealthy" || badRep.Summary.Fail == 0 || len(badRep.NextSteps) == 0 {
		t.Fatalf("expected unhealthy doctor report on bad key, got %+v", badRep)
	}
}

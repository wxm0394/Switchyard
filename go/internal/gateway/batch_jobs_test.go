package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wxm0394/Switchyard/internal/store"
)

func TestBatchJobsAggregationAndReportMerge(t *testing.T) {
	st := store.NewMemStore()
	c1 := 0.0012
	c2 := 0.0085
	_ = st.AddAudit(store.AuditRow{
		RequestID:       "req-1",
		Timestamp:       "2026-12-19T02:00:01Z",
		SelectedModelID: "Qwen/Qwen4-35B-A3B",
		BilledTokens:    1200,
		CostUSD:         &c1,
		LatencyMs:       850,
		StatusCode:      200,
		BatchID:         "night_20261219",
		TaskID:          "task_auth_tests",
	})
	_ = st.AddAudit(store.AuditRow{
		RequestID:       "req-2",
		Timestamp:       "2026-12-19T02:01:05Z",
		SelectedModelID: "gemini-2.5-pro",
		BilledTokens:    2400,
		CostUSD:         &c2,
		LatencyMs:       2100,
		StatusCode:      200,
		BatchID:         "night_20261219",
		TaskID:          "task_auth_tests",
	})

	gw := &Gateway{Store: st}

	// 1. Ingest a GemLatch batch report for the same batch_id.
	ingestPayload := `{
		"batch_id": "night_20261219",
		"status": "completed",
		"updated_at": "2026-12-19T02:02:00Z",
		"items": [
			{
				"id": "auth-tests",
				"task_id": "task_auth_tests",
				"status": "completed",
				"exit_code": 0,
				"backend": "api",
				"api_model": "gemini-2.5-pro",
				"escalated_from": "free_route",
				"isolation_branch": "night-factory/night_20261219/auth-tests",
				"acceptance_passed": true,
				"git_diff_stat": "auth_test.go | 42 +++",
				"summary": "Added edge-case auth tests and passed go test"
			}
		]
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/gateway/batches/ingest", bytes.NewBufferString(ingestPayload))
	rec := httptest.NewRecorder()
	gw.handleIngestBatchReport(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ingest status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// 2. Fetch GET /api/gateway/batches and verify merged attribution + report metadata.
	req2 := httptest.NewRequest(http.MethodGet, "/api/gateway/batches", nil)
	rec2 := httptest.NewRecorder()
	gw.handleListBatchJobs(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", rec2.Code, rec2.Body.String())
	}

	var resp BatchJobsResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.TotalBatches != 1 || len(resp.Batches) != 1 {
		t.Fatalf("expected 1 batch, got %+v", resp)
	}
	b := resp.Batches[0]
	if b.BatchID != "night_20261219" || b.Source != "merged" {
		t.Fatalf("unexpected batch header: %+v", b)
	}
	if b.CompletedTasks != 1 || b.EscalatedTasks != 1 || b.TotalRequests != 2 || b.TotalTokens != 3600 {
		t.Fatalf("unexpected batch totals: %+v", b)
	}
	if b.TotalCostUSD < 0.0096 || b.TotalCostUSD > 0.0098 {
		t.Fatalf("expected total_cost_usd ~0.0097, got %v", b.TotalCostUSD)
	}
	if len(b.Tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(b.Tasks))
	}
	tk := b.Tasks[0]
	if tk.IsolationBranch != "night-factory/night_20261219/auth-tests" {
		t.Fatalf("missing isolation branch: %+v", tk)
	}
	if tk.AcceptancePassed == nil || !*tk.AcceptancePassed {
		t.Fatalf("expected acceptance_passed=true, got %+v", tk)
	}
	if tk.EscalatedFrom != "free_route" {
		t.Fatalf("expected escalated_from=free_route, got %+v", tk)
	}
}

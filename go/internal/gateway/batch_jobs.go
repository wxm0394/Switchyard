package gateway

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/wxm0394/Switchyard/internal/store"
)

// BatchJobTask represents one GemLatch task inside a batch, combining
// Switchyard live audit_logs attribution (requests, tokens, USD cost, latency)
// with optional GemLatch batch report metadata (acceptance gate, branch, diff).
type BatchJobTask struct {
	TaskID           string   `json:"task_id"`
	ItemID           string   `json:"item_id,omitempty"`
	Status           string   `json:"status"`
	ExitCode         *int     `json:"exit_code,omitempty"`
	Backend          string   `json:"backend,omitempty"`
	ModelsUsed       []string `json:"models_used"`
	EscalatedFrom    string   `json:"escalated_from,omitempty"`
	IsolationBranch  string   `json:"isolation_branch,omitempty"`
	AcceptancePassed *bool    `json:"acceptance_passed,omitempty"`
	GitDiffStat      string   `json:"git_diff_stat,omitempty"`
	Summary          string   `json:"summary,omitempty"`
	Requests         int      `json:"requests"`
	Tokens           int      `json:"tokens"`
	CostUSD          float64  `json:"cost_usd"`
	LatencyMs        int      `json:"latency_ms"`
	Errors           int      `json:"errors"`
	LastSeen         string   `json:"last_seen,omitempty"`
}

// BatchJobSummary aggregates all tasks belonging to one batch_id.
type BatchJobSummary struct {
	BatchID        string         `json:"batch_id"`
	Status         string         `json:"status"`
	Source         string         `json:"source"`
	UpdatedAt      string         `json:"updated_at,omitempty"`
	TotalTasks     int            `json:"total_tasks"`
	CompletedTasks int            `json:"completed_tasks"`
	FailedTasks    int            `json:"failed_tasks"`
	EscalatedTasks int            `json:"escalated_tasks"`
	TotalRequests  int            `json:"total_requests"`
	TotalTokens    int            `json:"total_tokens"`
	TotalCostUSD   float64        `json:"total_cost_usd"`
	TotalLatencyMs int            `json:"total_latency_ms"`
	Tasks          []BatchJobTask `json:"tasks"`
}

// BatchJobsResponse is returned by GET /api/gateway/batches.
type BatchJobsResponse struct {
	Batches        []BatchJobSummary `json:"batches"`
	TotalBatches   int               `json:"total_batches"`
	TotalTasks     int               `json:"total_tasks"`
	TotalCostUSD   float64           `json:"total_cost_usd"`
	TotalTokens    int               `json:"total_tokens"`
	ReportsDir     string            `json:"reports_dir,omitempty"`
}

// gemlatchBatchReportInput matches GemLatch's delegate-batch JSON report and
// single-task DelegateReport JSON formats.
type gemlatchBatchReportInput struct {
	BatchID    string                   `json:"batch_id"`
	Status     string                   `json:"status"`
	UpdatedAt  string                   `json:"updated_at"`
	Items      []gemlatchBatchItemInput `json:"items"`
	// Single-task report fields (when ingesting a standalone DelegateReport JSON):
	TaskID           string `json:"task_id"`
	ExitCode         *int   `json:"exit_code"`
	Backend          string `json:"backend"`
	APIModel         string `json:"api_model"`
	EscalatedFrom    string `json:"escalated_from"`
	IsolationBranch  string `json:"isolation_branch"`
	AcceptancePassed *bool  `json:"acceptance_passed"`
	GitDiffStat      string `json:"git_diff_stat"`
	Summary          string `json:"summary"`
	DurationMs       int    `json:"duration_ms"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
}

type gemlatchBatchItemInput struct {
	ID               string `json:"id"`
	TaskID           string `json:"task_id"`
	Status           string `json:"status"`
	ExitCode         *int   `json:"exit_code"`
	DurationMs       int    `json:"duration_ms"`
	Summary          string `json:"summary"`
	IsolationBranch  string `json:"isolation_branch"`
	Backend          string `json:"backend"`
	APIModel         string `json:"api_model"`
	EscalatedFrom    string `json:"escalated_from"`
	AcceptancePassed *bool  `json:"acceptance_passed"`
	GitDiffStat      string `json:"git_diff_stat"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
}

type ingestedBatchReport struct {
	BatchID   string
	Status    string
	UpdatedAt string
	Items     []gemlatchBatchItemInput
}

func (g *Gateway) handleListBatchJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
		return
	}
	reportsDir := strings.TrimSpace(r.URL.Query().Get("reports_dir"))
	if reportsDir == "" {
		reportsDir = strings.TrimSpace(os.Getenv("SWITCHYARD_BATCH_REPORTS_DIR"))
	}
	resp := g.buildBatchJobsResponse(reportsDir)
	writeJSON(w, http.StatusOK, resp)
}

func (g *Gateway) handleIngestBatchReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
		return
	}
	body, err := readBounded(r.Body, defaultMaxBatchReportBytes, "batch report body")
	if err != nil {
		if isByteBudgetError(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]interface{}{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "read body: " + err.Error()})
		return
	}
	var raw gemlatchBatchReportInput
	if err := json.Unmarshal(body, &raw); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid GemLatch batch report JSON: " + err.Error()})
		return
	}
	rep, ok := normalizeIngestedReport(raw)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "report must contain batch_id with items, or a task_id"})
		return
	}
	g.batchReportsMu.Lock()
	if g.batchReports == nil {
		g.batchReports = make(map[string]ingestedBatchReport)
	}
	g.batchReports[rep.BatchID] = rep
	g.batchReportsMu.Unlock()

	full := g.buildBatchJobsResponse(strings.TrimSpace(os.Getenv("SWITCHYARD_BATCH_REPORTS_DIR")))
	for _, b := range full.Batches {
		if b.BatchID == rep.BatchID {
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"ingested": true,
				"batch":    b,
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ingested": true, "batch_id": rep.BatchID})
}

func normalizeIngestedReport(raw gemlatchBatchReportInput) (ingestedBatchReport, bool) {
	now := time.Now().UTC().Format(time.RFC3339)
	updated := strings.TrimSpace(raw.UpdatedAt)
	if updated == "" {
		updated = now
	}
	batchID := strings.TrimSpace(raw.BatchID)
	if len(raw.Items) > 0 {
		if batchID == "" {
			batchID = "batch_" + time.Now().UTC().Format("20060102_150405")
		}
		status := strings.TrimSpace(raw.Status)
		if status == "" {
			status = "completed"
		}
		return ingestedBatchReport{
			BatchID:   batchID,
			Status:    status,
			UpdatedAt: updated,
			Items:     raw.Items,
		}, true
	}
	if strings.TrimSpace(raw.TaskID) != "" {
		if batchID == "" {
			batchID = "standalone"
		}
		status := strings.TrimSpace(raw.Status)
		if status == "" {
			if raw.ExitCode != nil && *raw.ExitCode == 0 {
				status = "completed"
			} else {
				status = "failed"
			}
		}
		return ingestedBatchReport{
			BatchID:   batchID,
			Status:    status,
			UpdatedAt: updated,
			Items: []gemlatchBatchItemInput{{
				ID:               raw.TaskID,
				TaskID:           raw.TaskID,
				Status:           status,
				ExitCode:         raw.ExitCode,
				DurationMs:       raw.DurationMs,
				Summary:          raw.Summary,
				IsolationBranch:  raw.IsolationBranch,
				Backend:          raw.Backend,
				APIModel:         raw.APIModel,
				EscalatedFrom:    raw.EscalatedFrom,
				AcceptancePassed: raw.AcceptancePassed,
				GitDiffStat:      raw.GitDiffStat,
				PromptTokens:     raw.PromptTokens,
				CompletionTokens: raw.CompletionTokens,
			}},
		}, true
	}
	return ingestedBatchReport{}, false
}

func loadDiskBatchReports(dir string) []ingestedBatchReport {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []ingestedBatchReport
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil || len(data) > 4*1024*1024 {
			continue
		}
		var raw gemlatchBatchReportInput
		if json.Unmarshal(data, &raw) != nil {
			continue
		}
		if rep, ok := normalizeIngestedReport(raw); ok {
			out = append(out, rep)
		}
	}
	return out
}

func (g *Gateway) buildBatchJobsResponse(reportsDir string) BatchJobsResponse {
	type taskAgg struct {
		task      BatchJobTask
		modelSet  map[string]struct{}
		hasReport bool
	}
	type batchAgg struct {
		batch     BatchJobSummary
		tasks     map[string]*taskAgg
		hasAudit  bool
		hasReport bool
	}

	batches := make(map[string]*batchAgg)
	getBatch := func(batchID string) *batchAgg {
		b, ok := batches[batchID]
		if !ok {
			b = &batchAgg{
				batch: BatchJobSummary{
					BatchID: batchID,
					Status:  "running",
				},
				tasks: make(map[string]*taskAgg),
			}
			batches[batchID] = b
		}
		return b
	}
	getTask := func(b *batchAgg, taskID string) *taskAgg {
		t, ok := b.tasks[taskID]
		if !ok {
			t = &taskAgg{
				task: BatchJobTask{
					TaskID: taskID,
					Status: "running",
				},
				modelSet: make(map[string]struct{}),
			}
			b.tasks[taskID] = t
		}
		return t
	}

	// 1. Fold live audit_logs rows that carry BatchID or TaskID.
	if g.Store != nil {
		if rows, err := g.Store.ListAudit(500, 0); err == nil {
			for _, row := range rows {
				if row.BatchID == "" && row.TaskID == "" {
					continue
				}
				bid := row.BatchID
				if bid == "" {
					bid = "standalone"
				}
				tid := row.TaskID
				if tid == "" {
					tid = row.RequestID
				}
				b := getBatch(bid)
				b.hasAudit = true
				if row.Timestamp > b.batch.UpdatedAt {
					b.batch.UpdatedAt = row.Timestamp
				}
				t := getTask(b, tid)
				t.task.Requests++
				t.task.Tokens += row.BilledTokens
				if row.CostUSD != nil {
					t.task.CostUSD += *row.CostUSD
				}
				t.task.LatencyMs += row.LatencyMs
				if row.StatusCode >= 400 {
					t.task.Errors++
				}
				if row.SelectedModelID != "" {
					t.modelSet[row.SelectedModelID] = struct{}{}
				}
				if row.Timestamp > t.task.LastSeen {
					t.task.LastSeen = row.Timestamp
				}
				if t.task.Backend == "" {
					t.task.Backend = "api"
				}
			}
		}
	}

	// 2. Merge GemLatch reports from disk (optional) and in-memory ingested cache.
	allReports := loadDiskBatchReports(reportsDir)
	g.batchReportsMu.RLock()
	for _, rep := range g.batchReports {
		allReports = append(allReports, rep)
	}
	g.batchReportsMu.RUnlock()

	for _, rep := range allReports {
		b := getBatch(rep.BatchID)
		b.hasReport = true
		if rep.Status != "" {
			b.batch.Status = rep.Status
		}
		if rep.UpdatedAt > b.batch.UpdatedAt {
			b.batch.UpdatedAt = rep.UpdatedAt
		}
		for _, item := range rep.Items {
			tid := strings.TrimSpace(item.TaskID)
			if tid == "" {
				tid = strings.TrimSpace(item.ID)
			}
			if tid == "" {
				continue
			}
			t := getTask(b, tid)
			t.hasReport = true
			if item.ID != "" {
				t.task.ItemID = item.ID
			}
			if item.Status != "" {
				t.task.Status = item.Status
			}
			if item.ExitCode != nil {
				v := *item.ExitCode
				t.task.ExitCode = &v
			}
			if item.Backend != "" {
				t.task.Backend = item.Backend
			}
			if item.APIModel != "" {
				t.modelSet[item.APIModel] = struct{}{}
			}
			if item.EscalatedFrom != "" {
				t.task.EscalatedFrom = item.EscalatedFrom
				t.modelSet[item.EscalatedFrom] = struct{}{}
			}
			if item.IsolationBranch != "" {
				t.task.IsolationBranch = item.IsolationBranch
			}
			if item.AcceptancePassed != nil {
				v := *item.AcceptancePassed
				t.task.AcceptancePassed = &v
			}
			if item.GitDiffStat != "" {
				t.task.GitDiffStat = item.GitDiffStat
			}
			if item.Summary != "" {
				t.task.Summary = item.Summary
			}
			if t.task.Tokens == 0 && (item.PromptTokens > 0 || item.CompletionTokens > 0) {
				t.task.Tokens = item.PromptTokens + item.CompletionTokens
			}
			if t.task.LatencyMs == 0 && item.DurationMs > 0 {
				t.task.LatencyMs = item.DurationMs
			}
		}
	}

	// 3. Finalize summaries and sort deterministically.
	resp := BatchJobsResponse{
		Batches:    make([]BatchJobSummary, 0, len(batches)),
		ReportsDir: reportsDir,
	}
	for _, b := range batches {
		if b.hasAudit && b.hasReport {
			b.batch.Source = "merged"
		} else if b.hasReport {
			b.batch.Source = "report"
		} else {
			b.batch.Source = "audit_logs"
		}
		tasks := make([]BatchJobTask, 0, len(b.tasks))
		for _, ta := range b.tasks {
			models := make([]string, 0, len(ta.modelSet))
			for m := range ta.modelSet {
				models = append(models, m)
			}
			sort.Strings(models)
			ta.task.ModelsUsed = models
			if !ta.hasReport {
				if ta.task.Errors > 0 {
					ta.task.Status = "errors"
				} else {
					ta.task.Status = "active"
				}
			}
			b.batch.TotalTasks++
			if ta.task.Status == "completed" || (ta.task.ExitCode != nil && *ta.task.ExitCode == 0) {
				b.batch.CompletedTasks++
			} else if ta.task.Status == "failed" || ta.task.Status == "timed_out" || (ta.task.ExitCode != nil && *ta.task.ExitCode != 0) {
				b.batch.FailedTasks++
			}
			if ta.task.EscalatedFrom != "" {
				b.batch.EscalatedTasks++
			}
			b.batch.TotalRequests += ta.task.Requests
			b.batch.TotalTokens += ta.task.Tokens
			b.batch.TotalCostUSD += ta.task.CostUSD
			b.batch.TotalLatencyMs += ta.task.LatencyMs
			tasks = append(tasks, ta.task)
		}
		sort.Slice(tasks, func(i, j int) bool {
			if tasks[i].LastSeen != tasks[j].LastSeen {
				return tasks[i].LastSeen > tasks[j].LastSeen
			}
			return tasks[i].TaskID < tasks[j].TaskID
		})
		b.batch.Tasks = tasks
		if !b.hasReport {
			if b.batch.FailedTasks > 0 {
				b.batch.Status = "partial"
			} else {
				b.batch.Status = "active"
			}
		}
		resp.TotalTasks += b.batch.TotalTasks
		resp.TotalTokens += b.batch.TotalTokens
		resp.TotalCostUSD += b.batch.TotalCostUSD
		resp.Batches = append(resp.Batches, b.batch)
	}
	sort.Slice(resp.Batches, func(i, j int) bool {
		if resp.Batches[i].UpdatedAt != resp.Batches[j].UpdatedAt {
			return resp.Batches[i].UpdatedAt > resp.Batches[j].UpdatedAt
		}
		return resp.Batches[i].BatchID < resp.Batches[j].BatchID
	})
	resp.TotalBatches = len(resp.Batches)
	return resp
}

var _ = store.AuditRow{}

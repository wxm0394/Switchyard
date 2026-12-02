package gateway

import (
	"database/sql"
	"math"
	"sort"
	"time"

	"github.com/wxm0394/Switchyard/internal/store"
)

const DefaultHistoryDBPath = "/opt/switchyard-history/audit_history.db"

type CostModelBreakdown struct {
	ModelID      string   `json:"model_id"`
	CostUSD      *float64 `json:"cost_usd"`
	Tokens       int64    `json:"tokens"`
	Requests     int64    `json:"requests"`
	Estimated    bool     `json:"estimated,omitempty"`
	PriceUnknown bool     `json:"price_unknown,omitempty"`
}

type CostDayBreakdown struct {
	Date     string  `json:"date"`
	CostUSD  float64 `json:"cost_usd"`
	Tokens   int64   `json:"tokens"`
	Requests int64   `json:"requests"`
}

type CostClientBreakdown struct {
	ClientTokenName string  `json:"client_token_name"`
	CostUSD         float64 `json:"cost_usd"`
	Tokens          int64   `json:"tokens"`
	Requests        int64   `json:"requests"`
}

type CostSummaryResponse struct {
	Range              string                `json:"range"`
	TotalCostUSD       float64               `json:"total_cost_usd"`
	TotalTokens        int64                 `json:"total_tokens"`
	TotalRequests      int64                 `json:"total_requests"`
	ByModel            []CostModelBreakdown  `json:"by_model"`
	ByDay              []CostDayBreakdown    `json:"by_day"`
	ByClient           []CostClientBreakdown `json:"by_client"`
	UnknownPriceTokens int64                 `json:"unknown_price_tokens"`
	Note               string                `json:"note"`
}

func roundUSD2(v float64) float64 {
	return math.Round(v*100) / 100
}

// cstCutoffUTC computes the UTC start timestamp for a CST-day (UTC+8) window:
// CST day = previous UTC day 16:00:00 to current UTC day 16:00:00.
func cstCutoffUTC(nowUTC time.Time, rangeParam string) (string, time.Time) {
	normalized := "7d"
	days := 7
	switch rangeParam {
	case "today":
		normalized = "today"
		days = 1
	case "30d":
		normalized = "30d"
		days = 30
	case "7d":
		normalized = "7d"
		days = 7
	}
	cstZone := time.FixedZone("CST", 8*3600)
	nowCST := nowUTC.In(cstZone)
	todayStartCST := time.Date(nowCST.Year(), nowCST.Month(), nowCST.Day(), 0, 0, 0, 0, cstZone)
	cutoffCST := todayStartCST.AddDate(0, 0, -(days - 1))
	return normalized, cutoffCST.UTC()
}

// QueryCostSummary queries audit_history (or fallback audit_logs) and aggregates market-reference costs.
//
// Rule (user order 2026-11-15): the cost view only ever counts PRICED
// requests. Rows with cost_usd NULL — no price for the model, or no
// usage split to price from — are excluded from every aggregate
// (totals, by-model, by-day, by-client), so everything the view shows
// is priced and UnknownPriceTokens is always 0. The rows themselves are
// NOT deleted from audit_history: the usage ledger (token accounting,
// day tallies) keeps them; only the cost view stops counting them.
func QueryCostSummary(db *sql.DB, tableName string, rangeParam string, nowUTC time.Time) (CostSummaryResponse, error) {
	normalizedRange, cutoffUTC := cstCutoffUTC(nowUTC, rangeParam)
	cutoffISO := cutoffUTC.Format(time.RFC3339)

	resp := CostSummaryResponse{
		Range:    normalizedRange,
		ByModel:  []CostModelBreakdown{},
		ByDay:    []CostDayBreakdown{},
		ByClient: []CostClientBreakdown{},
		Note:     "参考价，按市价估算，非实际扣费",
	}

	// 1. Totals & unknown_price_tokens (always 0 now: NULL rows are filtered out below)
	totalsQuery := `
		SELECT
			COALESCE(SUM(CASE WHEN cost_usd IS NOT NULL THEN cost_usd ELSE 0 END), 0),
			COALESCE(SUM(COALESCE(billed_tokens, 0)), 0),
			COUNT(*),
			COALESCE(SUM(CASE WHEN cost_usd IS NULL THEN COALESCE(billed_tokens, 0) ELSE 0 END), 0)
		FROM ` + tableName + `
		WHERE timestamp >= ? AND cost_usd IS NOT NULL
	`
	var rawTotalCost float64
	if err := db.QueryRow(totalsQuery, cutoffISO).Scan(
		&rawTotalCost,
		&resp.TotalTokens,
		&resp.TotalRequests,
		&resp.UnknownPriceTokens,
	); err != nil {
		return resp, err
	}
	resp.TotalCostUSD = roundUSD2(rawTotalCost)

	// 2. Group by model_id (sorted by cost_usd DESC). Only models with at
	// least one priced row appear: unpriceable models never reach the view.
	modelQuery := `
		SELECT
			COALESCE(NULLIF(selected_model_id, ''), COALESCE(requested_model, 'unknown')) AS model_id,
			SUM(CASE WHEN cost_usd IS NOT NULL THEN cost_usd ELSE 0 END) AS sum_cost,
			COALESCE(SUM(COALESCE(billed_tokens, 0)), 0) AS sum_tokens,
			COUNT(*) AS req_count
		FROM ` + tableName + `
		WHERE timestamp >= ? AND cost_usd IS NOT NULL
		GROUP BY model_id
	`
	mRows, err := db.Query(modelQuery, cutoffISO)
	if err != nil {
		return resp, err
	}
	defer mRows.Close()

	for mRows.Next() {
		var modelID string
		var sumCost float64
		var tokens, reqs int64
		if err := mRows.Scan(&modelID, &sumCost, &tokens, &reqs); err != nil {
			return resp, err
		}
		pInfo, _ := LookupModelPrice(modelID)
		item := CostModelBreakdown{
			ModelID:   modelID,
			Tokens:    tokens,
			Requests:  reqs,
			Estimated: pInfo.Estimated,
		}
		// Every group here has at least one priced row (see the WHERE
		// clause above), so CostUSD is always set; PriceUnknown can no
		// longer occur and is kept only for response-shape compatibility.
		rounded := roundUSD2(sumCost)
		item.CostUSD = &rounded
		resp.ByModel = append(resp.ByModel, item)
	}

	sort.Slice(resp.ByModel, func(i, j int) bool {
		ci := 0.0
		if resp.ByModel[i].CostUSD != nil {
			ci = *resp.ByModel[i].CostUSD
		}
		cj := 0.0
		if resp.ByModel[j].CostUSD != nil {
			cj = *resp.ByModel[j].CostUSD
		}
		if ci != cj {
			return ci > cj
		}
		return resp.ByModel[i].Tokens > resp.ByModel[j].Tokens
	})

	// 3. Group by CST day (datetime(timestamp, '+8 hours'))
	dayQuery := `
		SELECT
			strftime('%Y-%m-%d', datetime(timestamp, '+8 hours')) AS cst_date,
			COALESCE(SUM(CASE WHEN cost_usd IS NOT NULL THEN cost_usd ELSE 0 END), 0) AS sum_cost,
			COALESCE(SUM(COALESCE(billed_tokens, 0)), 0) AS sum_tokens,
			COUNT(*) AS req_count
		FROM ` + tableName + `
		WHERE timestamp >= ? AND cost_usd IS NOT NULL
		GROUP BY cst_date
		ORDER BY cst_date ASC
	`
	dRows, err := db.Query(dayQuery, cutoffISO)
	if err != nil {
		return resp, err
	}
	defer dRows.Close()

	for dRows.Next() {
		var d CostDayBreakdown
		var rawCost float64
		if err := dRows.Scan(&d.Date, &rawCost, &d.Tokens, &d.Requests); err != nil {
			return resp, err
		}
		d.CostUSD = roundUSD2(rawCost)
		resp.ByDay = append(resp.ByDay, d)
	}

	// 4. Group by client_token_name
	clientQuery := `
		SELECT
			COALESCE(NULLIF(client_token_name, ''), '默认客户端令牌') AS client_name,
			COALESCE(SUM(CASE WHEN cost_usd IS NOT NULL THEN cost_usd ELSE 0 END), 0) AS sum_cost,
			COALESCE(SUM(COALESCE(billed_tokens, 0)), 0) AS sum_tokens,
			COUNT(*) AS req_count
		FROM ` + tableName + `
		WHERE timestamp >= ? AND cost_usd IS NOT NULL
		GROUP BY client_name
		ORDER BY sum_cost DESC, sum_tokens DESC
	`
	cRows, err := db.Query(clientQuery, cutoffISO)
	if err != nil {
		return resp, err
	}
	defer cRows.Close()

	for cRows.Next() {
		var c CostClientBreakdown
		var rawCost float64
		if err := cRows.Scan(&c.ClientTokenName, &rawCost, &c.Tokens, &c.Requests); err != nil {
			return resp, err
		}
		c.CostUSD = roundUSD2(rawCost)
		resp.ByClient = append(resp.ByClient, c)
	}

	return resp, nil
}

// summarizeStoreAuditCost computes a CostSummaryResponse directly from the live
// Store audit log slice when the external audit_history.db is not present.
func summarizeStoreAuditCost(logs []store.AuditRow, rangeParam string, nowUTC time.Time) CostSummaryResponse {
	normalizedRange, cutoffUTC := cstCutoffUTC(nowUTC, rangeParam)
	cutoffISO := cutoffUTC.Format(time.RFC3339)

	resp := CostSummaryResponse{
		Range:    normalizedRange,
		ByModel:  []CostModelBreakdown{},
		ByDay:    []CostDayBreakdown{},
		ByClient: []CostClientBreakdown{},
		Note:     "参考价，按市价估算，非实际扣费（来自实时审计日志）",
	}

	type agg struct {
		cost   float64
		tokens int64
		reqs   int64
	}
	byModel := map[string]*agg{}
	byDay := map[string]*agg{}
	byClient := map[string]*agg{}
	cstZone := time.FixedZone("CST", 8*3600)

	var totalCost float64
	for _, l := range logs {
		if l.CostUSD == nil || l.Timestamp < cutoffISO {
			continue
		}
		c := *l.CostUSD
		tok := int64(l.BilledTokens)
		totalCost += c
		resp.TotalTokens += tok
		resp.TotalRequests++

		mID := l.SelectedModelID
		if mID == "" {
			mID = l.RequestedModel
		}
		if mID == "" {
			mID = "unknown"
		}
		if byModel[mID] == nil {
			byModel[mID] = &agg{}
		}
		byModel[mID].cost += c
		byModel[mID].tokens += tok
		byModel[mID].reqs++

		dayStr := l.Timestamp
		if len(dayStr) >= 10 {
			dayStr = dayStr[:10]
		}
		if ts, err := time.Parse(time.RFC3339, l.Timestamp); err == nil {
			dayStr = ts.In(cstZone).Format("2006-01-02")
		}
		if byDay[dayStr] == nil {
			byDay[dayStr] = &agg{}
		}
		byDay[dayStr].cost += c
		byDay[dayStr].tokens += tok
		byDay[dayStr].reqs++

		clName := l.ClientTokenName
		if clName == "" {
			clName = "默认客户端令牌"
		}
		if byClient[clName] == nil {
			byClient[clName] = &agg{}
		}
		byClient[clName].cost += c
		byClient[clName].tokens += tok
		byClient[clName].reqs++
	}

	resp.TotalCostUSD = roundUSD2(totalCost)
	for mID, a := range byModel {
		pInfo, _ := LookupModelPrice(mID)
		rc := roundUSD2(a.cost)
		resp.ByModel = append(resp.ByModel, CostModelBreakdown{
			ModelID:   mID,
			CostUSD:   &rc,
			Tokens:    a.tokens,
			Requests:  a.reqs,
			Estimated: pInfo.Estimated,
		})
	}
	sort.Slice(resp.ByModel, func(i, j int) bool {
		return *resp.ByModel[i].CostUSD > *resp.ByModel[j].CostUSD
	})
	for d, a := range byDay {
		resp.ByDay = append(resp.ByDay, CostDayBreakdown{
			Date:     d,
			CostUSD:  roundUSD2(a.cost),
			Tokens:   a.tokens,
			Requests: a.reqs,
		})
	}
	sort.Slice(resp.ByDay, func(i, j int) bool {
		return resp.ByDay[i].Date < resp.ByDay[j].Date
	})
	for cl, a := range byClient {
		resp.ByClient = append(resp.ByClient, CostClientBreakdown{
			ClientTokenName: cl,
			CostUSD:         roundUSD2(a.cost),
			Tokens:          a.tokens,
			Requests:        a.reqs,
		})
	}
	sort.Slice(resp.ByClient, func(i, j int) bool {
		return resp.ByClient[i].CostUSD > resp.ByClient[j].CostUSD
	})
	return resp
}

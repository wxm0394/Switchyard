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
	case "all":
		// No cutoff: include every row in the ledger, from the first
		// retained record onward. The zero time formats to
		// 0001-01-01T00:00:00Z, which predates every audit row.
		return "all", time.Time{}
	}
	cstZone := time.FixedZone("CST", 8*3600)
	nowCST := nowUTC.In(cstZone)
	todayStartCST := time.Date(nowCST.Year(), nowCST.Month(), nowCST.Day(), 0, 0, 0, 0, cstZone)
	cutoffCST := todayStartCST.AddDate(0, 0, -(days - 1))
	return normalized, cutoffCST.UTC()
}

// QueryCostSummary queries audit_history (or fallback audit_logs) and aggregates market-reference costs.
//
// Rule (user decision 2026-12-03, supersedes the 2026-11-15 priced-only
// rule): usage counts EVERY row — TotalTokens / TotalRequests are the true
// totals across priced and unpriced models — while the dollar figure stays
// priced-only (rows with cost_usd NULL have no price, so they contribute
// $0). UnknownPriceTokens is the token total of the NULL-cost rows, so the
// panel can show how much usage has no price. The rows themselves are NOT
// deleted from audit_history: the usage ledger keeps them; only the $ view
// stops counting them.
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

	// 1. Totals & unknown_price_tokens. Tokens/requests count ALL rows
	// (priced + unpriced); the dollar sum is priced-only by the CASE.
	totalsQuery := `
		SELECT
			COALESCE(SUM(CASE WHEN cost_usd IS NOT NULL THEN cost_usd ELSE 0 END), 0),
			COALESCE(SUM(COALESCE(billed_tokens, 0)), 0),
			COUNT(*),
			COALESCE(SUM(CASE WHEN cost_usd IS NULL THEN COALESCE(billed_tokens, 0) ELSE 0 END), 0)
		FROM ` + tableName + `
		WHERE timestamp >= ?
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

	// 2. Group by model_id (sorted by cost_usd DESC). All models appear,
	// priced or not; a model with no priced row gets PriceUnknown=true and
	// a nil CostUSD (the panel shows its tokens with no dollar figure).
	modelQuery := `
		SELECT
			COALESCE(NULLIF(selected_model_id, ''), COALESCE(requested_model, 'unknown')) AS model_id,
			SUM(CASE WHEN cost_usd IS NOT NULL THEN cost_usd ELSE 0 END) AS sum_cost,
			COALESCE(SUM(COALESCE(billed_tokens, 0)), 0) AS sum_tokens,
			COUNT(*) AS req_count,
			SUM(CASE WHEN cost_usd IS NOT NULL THEN 1 ELSE 0 END) AS priced_count
		FROM ` + tableName + `
		WHERE timestamp >= ?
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
		var tokens, reqs, pricedCount int64
		if err := mRows.Scan(&modelID, &sumCost, &tokens, &reqs, &pricedCount); err != nil {
			return resp, err
		}
		pInfo, _ := LookupModelPrice(modelID)
		item := CostModelBreakdown{
			ModelID:   modelID,
			Tokens:    tokens,
			Requests:  reqs,
			Estimated: pInfo.Estimated,
		}
		if pricedCount == 0 {
			// No priced row for this model: no dollar figure, flag it.
			item.PriceUnknown = true
		} else {
			rounded := roundUSD2(sumCost)
			item.CostUSD = &rounded
		}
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

	// 3. Group by CST day (datetime(timestamp, '+8 hours')). Tokens and
	// requests count all rows; the dollar sum stays priced-only.
	dayQuery := `
		SELECT
			strftime('%Y-%m-%d', datetime(timestamp, '+8 hours')) AS cst_date,
			COALESCE(SUM(CASE WHEN cost_usd IS NOT NULL THEN cost_usd ELSE 0 END), 0) AS sum_cost,
			COALESCE(SUM(COALESCE(billed_tokens, 0)), 0) AS sum_tokens,
			COUNT(*) AS req_count
		FROM ` + tableName + `
		WHERE timestamp >= ?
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

	// 4. Group by client_token_name. Tokens and requests count all rows;
	// the dollar sum stays priced-only.
	clientQuery := `
		SELECT
			COALESCE(NULLIF(client_token_name, ''), '默认客户端令牌') AS client_name,
			COALESCE(SUM(CASE WHEN cost_usd IS NOT NULL THEN cost_usd ELSE 0 END), 0) AS sum_cost,
			COALESCE(SUM(COALESCE(billed_tokens, 0)), 0) AS sum_tokens,
			COUNT(*) AS req_count
		FROM ` + tableName + `
		WHERE timestamp >= ?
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
		priced int64
	}
	byModel := map[string]*agg{}
	byDay := map[string]*agg{}
	byClient := map[string]*agg{}
	cstZone := time.FixedZone("CST", 8*3600)

	var totalCost float64
	for _, l := range logs {
		if l.Timestamp < cutoffISO {
			continue
		}
		// Tokens/requests count every row; the dollar figure is priced-only.
		tok := int64(l.BilledTokens)
		resp.TotalTokens += tok
		resp.TotalRequests++
		var c float64
		priced := false
		if l.CostUSD != nil {
			c = *l.CostUSD
			totalCost += c
			priced = true
		} else {
			resp.UnknownPriceTokens += tok
		}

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
		if priced {
			byModel[mID].priced++
		}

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
		if priced {
			byDay[dayStr].priced++
		}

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
		if priced {
			byClient[clName].priced++
		}
	}

	resp.TotalCostUSD = roundUSD2(totalCost)
	for mID, a := range byModel {
		pInfo, _ := LookupModelPrice(mID)
		item := CostModelBreakdown{
			ModelID:   mID,
			Tokens:    a.tokens,
			Requests:  a.reqs,
			Estimated: pInfo.Estimated,
		}
		if a.priced == 0 {
			item.PriceUnknown = true
		} else {
			rc := roundUSD2(a.cost)
			item.CostUSD = &rc
		}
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

// mergeLiveAuditIntoCostSummary merges unarchived rows from the live Store
// audit_logs table into a CostSummaryResponse queried from audit_history.db,
// deduplicating by request_id so panel totals reflect newly completed requests
// immediately without waiting for the external history archival cron.
func mergeLiveAuditIntoCostSummary(
	base CostSummaryResponse,
	liveLogs []store.AuditRow,
	archivedIDs map[string]bool,
	rangeParam string,
	nowUTC time.Time,
) CostSummaryResponse {
	_, cutoffUTC := cstCutoffUTC(nowUTC, rangeParam)
	cutoffISO := cutoffUTC.Format(time.RFC3339)

	pending := make([]store.AuditRow, 0, len(liveLogs))
	for _, l := range liveLogs {
		if l.RequestID != "" && archivedIDs[l.RequestID] {
			continue
		}
		if l.Timestamp < cutoffISO {
			continue
		}
		pending = append(pending, l)
	}
	if len(pending) == 0 {
		return base
	}

	type modelAgg struct {
		cost         float64
		tokens       int64
		reqs         int64
		priced       bool
		estimated    bool
	}
	byModel := make(map[string]*modelAgg, len(base.ByModel)+len(pending))
	for _, m := range base.ByModel {
		c := 0.0
		priced := m.CostUSD != nil && !m.PriceUnknown
		if m.CostUSD != nil {
			c = *m.CostUSD
		}
		byModel[m.ModelID] = &modelAgg{
			cost:      c,
			tokens:    m.Tokens,
			reqs:      m.Requests,
			priced:    priced,
			estimated: m.Estimated,
		}
	}

	type simpleAgg struct {
		cost   float64
		tokens int64
		reqs   int64
	}
	byDay := make(map[string]*simpleAgg, len(base.ByDay)+4)
	for _, d := range base.ByDay {
		byDay[d.Date] = &simpleAgg{cost: d.CostUSD, tokens: d.Tokens, reqs: d.Requests}
	}
	byClient := make(map[string]*simpleAgg, len(base.ByClient)+4)
	for _, c := range base.ByClient {
		byClient[c.ClientTokenName] = &simpleAgg{cost: c.CostUSD, tokens: c.Tokens, reqs: c.Requests}
	}

	cstZone := time.FixedZone("CST", 8*3600)
	totalCost := base.TotalCostUSD
	totalTokens := base.TotalTokens
	totalReqs := base.TotalRequests
	unknownPriceTokens := base.UnknownPriceTokens

	for _, l := range pending {
		tok := int64(l.BilledTokens)
		totalTokens += tok
		totalReqs++
		var c float64
		priced := false
		if l.CostUSD != nil {
			c = *l.CostUSD
			totalCost += c
			priced = true
		} else {
			unknownPriceTokens += tok
		}

		mID := l.SelectedModelID
		if mID == "" {
			mID = l.RequestedModel
		}
		if mID == "" {
			mID = "unknown"
		}
		ma := byModel[mID]
		if ma == nil {
			pInfo, _ := LookupModelPrice(mID)
			ma = &modelAgg{estimated: pInfo.Estimated}
			byModel[mID] = ma
		}
		ma.cost += c
		ma.tokens += tok
		ma.reqs++
		if priced {
			ma.priced = true
		}

		dayStr := l.Timestamp
		if len(dayStr) >= 10 {
			dayStr = dayStr[:10]
		}
		if ts, err := time.Parse(time.RFC3339, l.Timestamp); err == nil {
			dayStr = ts.In(cstZone).Format("2006-01-02")
		} else if ts, err := time.Parse("2006-01-02T15:04:05.000Z07:00", l.Timestamp); err == nil {
			dayStr = ts.In(cstZone).Format("2006-01-02")
		}
		da := byDay[dayStr]
		if da == nil {
			da = &simpleAgg{}
			byDay[dayStr] = da
		}
		da.cost += c
		da.tokens += tok
		da.reqs++

		cName := l.ClientTokenName
		if cName == "" {
			cName = "默认客户端令牌"
		}
		ca := byClient[cName]
		if ca == nil {
			ca = &simpleAgg{}
			byClient[cName] = ca
		}
		ca.cost += c
		ca.tokens += tok
		ca.reqs++
	}

	out := base
	out.TotalCostUSD = roundUSD2(totalCost)
	out.TotalTokens = totalTokens
	out.TotalRequests = totalReqs
	out.UnknownPriceTokens = unknownPriceTokens

	out.ByModel = make([]CostModelBreakdown, 0, len(byModel))
	for mID, a := range byModel {
		item := CostModelBreakdown{
			ModelID:   mID,
			Tokens:    a.tokens,
			Requests:  a.reqs,
			Estimated: a.estimated,
		}
		if !a.priced {
			item.PriceUnknown = true
		} else {
			r := roundUSD2(a.cost)
			item.CostUSD = &r
		}
		out.ByModel = append(out.ByModel, item)
	}
	sort.Slice(out.ByModel, func(i, j int) bool {
		ci, cj := 0.0, 0.0
		if out.ByModel[i].CostUSD != nil {
			ci = *out.ByModel[i].CostUSD
		}
		if out.ByModel[j].CostUSD != nil {
			cj = *out.ByModel[j].CostUSD
		}
		if ci != cj {
			return ci > cj
		}
		return out.ByModel[i].Tokens > out.ByModel[j].Tokens
	})

	out.ByDay = make([]CostDayBreakdown, 0, len(byDay))
	for day, a := range byDay {
		out.ByDay = append(out.ByDay, CostDayBreakdown{
			Date:     day,
			CostUSD:  roundUSD2(a.cost),
			Tokens:   a.tokens,
			Requests: a.reqs,
		})
	}
	sort.Slice(out.ByDay, func(i, j int) bool { return out.ByDay[i].Date < out.ByDay[j].Date })

	out.ByClient = make([]CostClientBreakdown, 0, len(byClient))
	for cname, a := range byClient {
		out.ByClient = append(out.ByClient, CostClientBreakdown{
			ClientTokenName: cname,
			CostUSD:         roundUSD2(a.cost),
			Tokens:          a.tokens,
			Requests:        a.reqs,
		})
	}
	sort.Slice(out.ByClient, func(i, j int) bool {
		if out.ByClient[i].CostUSD != out.ByClient[j].CostUSD {
			return out.ByClient[i].CostUSD > out.ByClient[j].CostUSD
		}
		return out.ByClient[i].Tokens > out.ByClient[j].Tokens
	})

	return out
}

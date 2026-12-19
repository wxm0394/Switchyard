package gateway

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheMaxEntries = 256
	defaultCacheMaxBytes   = 32 * 1024 * 1024 // 32 MiB
	defaultOptInCacheTTL   = 300 * time.Second
	maxCacheTTL            = 24 * time.Hour
)

type cacheEntry struct {
	key        string
	body       []byte
	statusCode int
	model      string
	createdAt  time.Time
	expiresAt  time.Time
	sizeBytes  int64
	elem       *list.Element
}

type cacheStats struct {
	Entries       int     `json:"entries"`
	TotalBytes    int64   `json:"total_bytes"`
	MaxEntries    int     `json:"max_entries"`
	MaxBytes      int64   `json:"max_bytes"`
	DefaultTTLSec int     `json:"default_ttl_sec"`
	Hits          int64   `json:"hits"`
	Misses        int64   `json:"misses"`
	Evictions     int64   `json:"evictions"`
	HitRate       float64 `json:"hit_rate"`
}

// responseCache is a bounded, thread-safe LRU+TTL deterministic response cache
// modeled after GemLatch's delegate/cache.rs.
type responseCache struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64
	totalBytes int64
	items      map[string]*cacheEntry
	lru        *list.List // front = most recently used
	hits       int64
	misses     int64
	evictions  int64
}

func newResponseCache(maxEntries int, maxBytes int64) *responseCache {
	if maxEntries <= 0 {
		maxEntries = defaultCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultCacheMaxBytes
	}
	return &responseCache{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		items:      make(map[string]*cacheEntry),
		lru:        list.New(),
	}
}

func (c *responseCache) Get(key string) (*cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	ent, ok := c.items[key]
	if !ok {
		c.misses++
		return nil, false
	}
	if time.Now().After(ent.expiresAt) {
		c.removeLocked(ent)
		c.misses++
		return nil, false
	}
	c.lru.MoveToFront(ent.elem)
	c.hits++
	// Return a safe copy of body bytes.
	cp := *ent
	cp.body = append([]byte(nil), ent.body...)
	return &cp, true
}

func (c *responseCache) Set(key string, statusCode int, model string, body []byte, ttl time.Duration) bool {
	if key == "" || len(body) == 0 || ttl <= 0 {
		return false
	}
	if int64(len(body)) > defaultMaxCacheEntryBytes || int64(len(body)) > c.maxBytes {
		return false
	}
	if ttl > maxCacheTTL {
		ttl = maxCacheTTL
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.items[key]; ok {
		c.removeLocked(existing)
	}

	now := time.Now()
	ent := &cacheEntry{
		key:        key,
		body:       append([]byte(nil), body...),
		statusCode: statusCode,
		model:      model,
		createdAt:  now,
		expiresAt:  now.Add(ttl),
		sizeBytes:  int64(len(body)),
	}
	ent.elem = c.lru.PushFront(ent)
	c.items[key] = ent
	c.totalBytes += ent.sizeBytes

	for len(c.items) > c.maxEntries || c.totalBytes > c.maxBytes {
		back := c.lru.Back()
		if back == nil {
			break
		}
		victim := back.Value.(*cacheEntry)
		c.removeLocked(victim)
		c.evictions++
	}
	return true
}

func (c *responseCache) removeLocked(ent *cacheEntry) {
	if ent.elem != nil {
		c.lru.Remove(ent.elem)
		ent.elem = nil
	}
	delete(c.items, ent.key)
	c.totalBytes -= ent.sizeBytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

func (c *responseCache) Clear() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.items)
	c.items = make(map[string]*cacheEntry)
	c.lru.Init()
	c.totalBytes = 0
	return n
}

func (c *responseCache) Stats() cacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	totalLookups := c.hits + c.misses
	rate := 0.0
	if totalLookups > 0 {
		rate = float64(c.hits) / float64(totalLookups)
	}
	return cacheStats{
		Entries:       len(c.items),
		TotalBytes:    c.totalBytes,
		MaxEntries:    c.maxEntries,
		MaxBytes:      c.maxBytes,
		DefaultTTLSec: defaultGlobalCacheTTLSec(),
		Hits:          c.hits,
		Misses:        c.misses,
		Evictions:     c.evictions,
		HitRate:       rate,
	}
}

var (
	gatewayCacheOnce sync.Once
	gatewayCacheInst *responseCache
)

func (g *Gateway) respCache() *responseCache {
	gatewayCacheOnce.Do(func() {
		maxEntries := defaultCacheMaxEntries
		if raw := strings.TrimSpace(os.Getenv("SWITCHYARD_CACHE_MAX_ENTRIES")); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				maxEntries = n
			}
		}
		maxBytes := envByteBudget("SWITCHYARD_CACHE_MAX_BYTES", defaultCacheMaxBytes)
		gatewayCacheInst = newResponseCache(maxEntries, maxBytes)
	})
	return gatewayCacheInst
}

func defaultGlobalCacheTTLSec() int {
	raw := strings.TrimSpace(os.Getenv("SWITCHYARD_CACHE_TTL_SEC"))
	if raw == "" {
		return 0
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	return 0
}

type cachePolicy struct {
	Enabled bool
	TTL     time.Duration
}

// resolveChatCachePolicy determines whether a chat request is eligible for
// deterministic caching:
//   - Never caches streaming requests or requests with no-cache/bypass headers.
//   - Opt-in via `X-Switchyard-Cache: on` or `X-Switchyard-Cache-TTL: <sec>`.
//   - When `SWITCHYARD_CACHE_TTL_SEC > 0`, automatically caches non-streaming
//     requests whose `temperature` is explicitly 0.
func resolveChatCachePolicy(r *http.Request, raw map[string]interface{}, isStream bool) cachePolicy {
	if isStream || raw == nil {
		return cachePolicy{}
	}
	if r != nil {
		cc := strings.ToLower(r.Header.Get("Cache-Control"))
		if strings.Contains(cc, "no-store") || strings.Contains(cc, "no-cache") {
			return cachePolicy{}
		}
		hdr := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Switchyard-Cache")))
		if hdr == "0" || hdr == "false" || hdr == "off" || hdr == "no" || hdr == "bypass" || hdr == "no-cache" {
			return cachePolicy{}
		}
		if rawTTL := strings.TrimSpace(r.Header.Get("X-Switchyard-Cache-TTL")); rawTTL != "" {
			if sec, err := strconv.Atoi(rawTTL); err == nil && sec > 0 {
				return cachePolicy{Enabled: true, TTL: time.Duration(sec) * time.Second}
			}
		}
		if hdr == "1" || hdr == "true" || hdr == "on" || hdr == "yes" {
			ttl := defaultOptInCacheTTL
			if gsec := defaultGlobalCacheTTLSec(); gsec > 0 {
				ttl = time.Duration(gsec) * time.Second
			}
			return cachePolicy{Enabled: true, TTL: ttl}
		}
	}

	gsec := defaultGlobalCacheTTLSec()
	if gsec <= 0 {
		return cachePolicy{}
	}
	// Automatic caching only when temperature is explicitly 0 (deterministic).
	if temp, ok := floatValOK(raw["temperature"]); ok && temp == 0 {
		return cachePolicy{Enabled: true, TTL: time.Duration(gsec) * time.Second}
	}
	return cachePolicy{}
}

func resolveMCPCachePolicy(r *http.Request) cachePolicy {
	if r == nil {
		return cachePolicy{}
	}
	hdr := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Switchyard-Cache")))
	if hdr == "0" || hdr == "false" || hdr == "off" || hdr == "no" || hdr == "bypass" {
		return cachePolicy{}
	}
	if rawTTL := strings.TrimSpace(r.Header.Get("X-Switchyard-Cache-TTL")); rawTTL != "" {
		if sec, err := strconv.Atoi(rawTTL); err == nil && sec > 0 {
			return cachePolicy{Enabled: true, TTL: time.Duration(sec) * time.Second}
		}
	}
	if hdr == "1" || hdr == "true" || hdr == "on" || hdr == "yes" {
		ttl := defaultOptInCacheTTL
		if gsec := defaultGlobalCacheTTLSec(); gsec > 0 {
			ttl = time.Duration(gsec) * time.Second
		}
		return cachePolicy{Enabled: true, TTL: ttl}
	}
	return cachePolicy{}
}

func floatValOK(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

// computeChatCacheKey builds a deterministic SHA-256 fingerprint over the
// canonical semantic fields of a chat request (ignoring volatile metadata).
func computeChatCacheKey(format, model string, raw map[string]interface{}) string {
	canonical := map[string]interface{}{
		"v":      "switchyard-cache-v1",
		"format": format,
		"model":  model,
	}
	for _, field := range []string{
		"messages",
		"system",
		"tools",
		"tool_choice",
		"response_format",
		"max_tokens",
		"max_completion_tokens",
		"temperature",
		"top_p",
		"seed",
		"stop",
		"reasoning_effort",
		"thinking",
	} {
		if val, ok := raw[field]; ok && val != nil {
			canonical[field] = val
		}
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func computeMCPCacheKey(toolName string, args map[string]interface{}) string {
	canonical := map[string]interface{}{
		"v":    "switchyard-mcp-cache-v1",
		"tool": toolName,
		"args": args,
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (g *Gateway) handleCache(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, g.respCache().Stats())
	case http.MethodDelete:
		cleared := g.respCache().Clear()
		writeJSON(w, http.StatusOK, map[string]interface{}{"cleared": cleared})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": "method not allowed"})
	}
}

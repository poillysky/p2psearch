package api

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/p2psearch/p2psearch/internal/engine"
)

const rexHubMaxFetch = 2000

// rexHubLink mirrors RexHub's ScopeSearchLink.
type rexHubLink struct {
	Label    string `json:"label"`
	URL      string `json:"url"`
	Password string `json:"password"`
}

// rexHubItem mirrors RexHub's ScopeSearchItem. Extra p2psearch fields are
// additive and ignored by RexHub's decoder.
type rexHubItem struct {
	ID          string       `json:"id"`
	Hash        *string      `json:"hash"`
	Source      string       `json:"source"`
	SourceLabel string       `json:"sourceLabel"`
	Category    string       `json:"category"`
	Title       string       `json:"title"`
	SizeBytes   int64        `json:"sizeBytes"`
	SizeLabel   string       `json:"sizeLabel"`
	PublishedAt *string      `json:"publishedAt"`
	Magnet      *string      `json:"magnet"`
	ED2K        *string      `json:"ed2k"`
	Links       []rexHubLink `json:"links"`
	ThumbURL    *string      `json:"thumbUrl"`
	DetailKind  *string      `json:"detailKind"`
	DetailID    *string      `json:"detailId"`
	BoardFid    *string      `json:"boardFid"`

	// p2psearch extras (not required by RexHub).
	ED2KHash        string `json:"ed2kHash,omitempty"`
	Sources         int    `json:"sources"`
	CompleteSources int    `json:"completeSources"`
	Extension       string `json:"extension,omitempty"`
	FileType        string `json:"fileType,omitempty"`
	Network         string `json:"network,omitempty"`
}

type rexHubSearchResponse struct {
	Scope        string            `json:"scope"`
	Keyword      string            `json:"keyword"`
	Page         int               `json:"page"`
	SourceErrors map[string]string `json:"sourceErrors"`
	Items        []rexHubItem      `json:"items"`
	HasMore      bool              `json:"hasMore"`
	Warnings     []string          `json:"warnings,omitempty"`
	Mode         string            `json:"mode,omitempty"`
	ElapsedMs    int64             `json:"elapsedMs,omitempty"`
	Cached       bool              `json:"cached,omitempty"`
}

func generateAPIKey() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "p2p_" + hex.EncodeToString(buf), nil
}

// handleAPIKey generates or clears the key used by the RexHub integration API.
func (s *Server) handleAPIKey(w http.ResponseWriter, r *http.Request) {
	if s.App == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "config unavailable"})
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	var newKey string
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "generate":
		key, err := generateAPIKey()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "generate key failed"})
			return
		}
		newKey = key
	case "clear":
		newKey = ""
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action must be generate or clear"})
		return
	}

	s.mu.Lock()
	if s.App == nil {
		s.mu.Unlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "config unavailable"})
		return
	}
	before := s.App.APIKey
	s.App.APIKey = newKey
	err := s.App.Save()
	if err != nil {
		s.App.APIKey = before
		s.mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"api_key": newKey,
		"enabled": newKey != "",
	})
}

// requireAPIKey protects the RexHub integration endpoints.
func (s *Server) requireAPIKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.RLock()
		key := ""
		if s.App != nil {
			key = s.App.APIKey
		}
		s.mu.RUnlock()
		if key == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "API Key 未生成，请先在设置页生成"})
			return
		}
		got := strings.TrimSpace(r.Header.Get("X-API-Key"))
		if got == "" {
			auth := strings.TrimSpace(r.Header.Get("Authorization"))
			if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
				got = strings.TrimSpace(auth[7:])
			}
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "API Key 无效"})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleRexHubPing(w http.ResponseWriter, r *http.Request) {
	ready := s.Engine != nil && s.Engine.Status().Ready
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"service": "p2psearch",
		"ready":   ready,
		"time":    time.Now().Format(time.RFC3339),
	})
}

// handleRexHubSearch serves search results in RexHub's /search/scope shape.
func (s *Server) handleRexHubSearch(w http.ResponseWriter, r *http.Request) {
	if s.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine not started"})
		return
	}
	q := r.URL.Query()
	keyword := strings.TrimSpace(q.Get("keyword"))
	if keyword == "" {
		keyword = strings.TrimSpace(q.Get("q"))
	}
	if keyword == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "keyword is required"})
		return
	}

	scope := strings.TrimSpace(q.Get("scope"))
	if scope == "" {
		scope = "movie"
	}
	page := parseIntDefault(q.Get("page"), 1)
	if page < 1 {
		page = 1
	}
	pageSize := parseIntDefault(q.Get("page_size"), 20)
	if pageSize < 1 {
		pageSize = 1
	}
	if pageSize > 100 {
		pageSize = 100
	}
	sortType := strings.ToLower(strings.TrimSpace(q.Get("sort_type")))
	if sortType == "" {
		sortType = "relevance"
	}
	filterSize := strings.ToLower(strings.TrimSpace(q.Get("filter_size")))
	if filterSize == "" {
		filterSize = "all"
	}
	filterTime := strings.ToLower(strings.TrimSpace(q.Get("filter_time")))
	if filterTime == "" {
		filterTime = "all"
	}
	sourceParam := strings.ToLower(strings.TrimSpace(q.Get("source")))
	hashMode := strings.ToLower(strings.TrimSpace(q.Get("hash_mode")))
	mode := engine.ParseSearchMode(q.Get("mode"))

	warnings := make([]string, 0, 2)
	if sourceParam != "" && sourceParam != "all" && sourceParam != "p2psearch" && sourceParam != "ed2k" {
		writeJSON(w, http.StatusOK, rexHubSearchResponse{
			Scope:        scope,
			Keyword:      keyword,
			Page:         page,
			SourceErrors: map[string]string{},
			Items:        []rexHubItem{},
			HasMore:      false,
			Warnings:     []string{"p2psearch 端点仅提供 p2psearch 源，已忽略 source=" + sourceParam},
			Mode:         string(mode),
		})
		return
	}

	var minSize, maxSize int64
	switch filterSize {
	case "lt100mb":
		maxSize = 100 << 20
	case "gt100mb-lt500mb":
		minSize, maxSize = 100<<20, 500<<20
	case "gt500mb-lt1gb":
		minSize, maxSize = 500<<20, 1<<30
	case "gt1gb-lt5gb":
		minSize, maxSize = 1<<30, 5<<30
	case "gt5gb":
		minSize = 5 << 30
	}
	if filterTime != "all" {
		warnings = append(warnings, "p2psearch 不提供发布时间，已忽略 filter_time="+filterTime)
	}
	if sortType == "date" {
		warnings = append(warnings, "p2psearch 不提供发布时间，date 排序按默认顺序返回")
	}

	wait := 15 * time.Second
	s.mu.RLock()
	if s.App != nil && s.App.DefaultWait > 0 {
		wait = s.App.DefaultWait
		if wait > 15*time.Second {
			wait = 15 * time.Second
		}
	}
	s.mu.RUnlock()
	if v := strings.TrimSpace(q.Get("wait")); v != "" {
		if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
			wait = time.Duration(sec) * time.Second
			if wait > 60*time.Second {
				wait = 60 * time.Second
			}
		}
	}

	want := page*pageSize + 1
	if want > rexHubMaxFetch {
		warnings = append(warnings, fmt.Sprintf("深分页单次最多取 %d 条，超出部分未返回", rexHubMaxFetch))
	}
	opts := engine.SearchOpts{
		Wait:      wait,
		Limit:     want,
		Mode:      mode,
		MinSize:   minSize,
		MaxSize:   maxSize,
		FileType:  strings.TrimSpace(q.Get("file_type")),
		Extension: strings.TrimSpace(q.Get("extension")),
	}
	if v := strings.ToLower(strings.TrimSpace(q.Get("strict"))); v == "1" || v == "true" || v == "yes" {
		opts.Strict = true
	}
	if v := strings.TrimSpace(q.Get("min_sources")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.MinSources = n
		}
	}
	if v := strings.TrimSpace(q.Get("min_complete_sources")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.MinCompleteSources = n
		}
	}

	s.rexHubCacheOnce.Do(func() {
		s.rexHubCache = newRexHubSearchCache()
	})
	cacheKey := rexHubCacheKey(keyword, opts, wait)
	entry, hit := s.rexHubCache.get(cacheKey, time.Now())
	needFetch := true
	fetchLimit := want
	if fetchLimit > rexHubMaxFetch {
		fetchLimit = rexHubMaxFetch
	}
	var results []engine.Result
	elapsedMs := int64(0)
	errText := ""
	cached := false
	if hit {
		if len(entry.results) >= want || entry.complete {
			results = entry.results
			elapsedMs = entry.elapsedMs
			errText = entry.errText
			needFetch = false
			cached = true
		} else {
			// Cache has a shallow prefix; widen once so subsequent pages hit.
			if fetchLimit < rexHubCacheGrowFetch {
				fetchLimit = rexHubCacheGrowFetch
			}
			if fetchLimit > rexHubMaxFetch {
				fetchLimit = rexHubMaxFetch
			}
		}
	} else if sortType == "size" && fetchLimit < rexHubCacheGrowFetch {
		// Sorting by size needs a wider window up-front so later pages stay stable.
		fetchLimit = rexHubCacheGrowFetch
		if fetchLimit > rexHubMaxFetch {
			fetchLimit = rexHubMaxFetch
		}
	}
	if needFetch {
		opts.Limit = fetchLimit
		resp, err := s.runSyncSearch(r.Context(), keyword, opts, "rexhub")
		if err != nil {
			status := searchErrorCode(err)
			if errors.Is(err, engine.ErrModeUnavailable) {
				status = http.StatusBadRequest
			}
			writeJSON(w, status, map[string]any{
				"error":        err.Error(),
				"sourceErrors": map[string]string{"p2psearch": err.Error()},
			})
			return
		}
		results = append([]engine.Result(nil), resp.Results...)
		if hit && entry != nil && len(entry.results) > 0 {
			// Growing an existing cache must keep the already-served prefix
			// stable so page 1 does not change after page 2 triggers a wider fetch.
			results = mergeRexHubResults(entry.results, results)
		}
		elapsedMs = resp.ElapsedMs
		errText = resp.Error
		s.rexHubCache.put(cacheKey, &rexHubCacheEntry{
			results:   results,
			fetchedAt: time.Now(),
			complete:  len(resp.Results) < fetchLimit && strings.EqualFold(resp.State, "FINISHED"),
			elapsedMs: elapsedMs,
			errText:   errText,
		})
	}

	results = append([]engine.Result(nil), results...)
	if sortType == "size" {
		sort.SliceStable(results, func(i, j int) bool {
			return results[i].FileSize > results[j].FileSize
		})
	}

	offset := (page - 1) * pageSize
	items := make([]rexHubItem, 0, pageSize)
	if offset < len(results) {
		end := offset + pageSize
		if end > len(results) {
			end = len(results)
		}
		for _, item := range results[offset:end] {
			items = append(items, toRexHubItem(item, hashMode))
		}
	}
	hasMore := len(results) > offset+len(items)
	sourceErrors := map[string]string{}
	if errText != "" {
		sourceErrors["p2psearch"] = errText
	}

	writeJSON(w, http.StatusOK, rexHubSearchResponse{
		Scope:        scope,
		Keyword:      keyword,
		Page:         page,
		SourceErrors: sourceErrors,
		Items:        items,
		HasMore:      hasMore,
		Warnings:     warnings,
		Mode:         string(mode),
		ElapsedMs:    elapsedMs,
		Cached:       cached,
	})
}

func mergeRexHubResults(prev, fresh []engine.Result) []engine.Result {
	out := make([]engine.Result, 0, len(prev)+len(fresh))
	seen := make(map[string]struct{}, len(prev)+len(fresh))
	add := func(r engine.Result) {
		key := r.Hash
		if key == "" {
			key = fmt.Sprintf("%s|%d", r.FileName, r.FileSize)
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, r)
	}
	for _, r := range prev {
		add(r)
	}
	for _, r := range fresh {
		add(r)
	}
	return out
}

func toRexHubItem(r engine.Result, hashMode string) rexHubItem {
	item := rexHubItem{
		ID:              rexHubItemID(r),
		Source:          "p2psearch",
		SourceLabel:     "P2P Search",
		Category:        "torrent",
		Title:           r.FileName,
		SizeBytes:       r.FileSize,
		SizeLabel:       formatSizeLabel(r.FileSize),
		Links:           []rexHubLink{},
		ED2KHash:        r.Hash,
		Sources:         r.Sources,
		CompleteSources: r.CompleteSources,
		Extension:       r.Extension,
		FileType:        r.FileType,
		Network:         r.Source,
	}
	if hashMode == "ed2k" && r.Hash != "" {
		h := r.Hash
		item.Hash = &h
	}
	if r.ED2K != "" {
		e := r.ED2K
		item.ED2K = &e
	}
	return item
}

func rexHubItemID(r engine.Result) string {
	if r.Hash != "" {
		return "p2psearch:" + r.Hash
	}
	return fmt.Sprintf("p2psearch:%s|%d", r.FileName, r.FileSize)
}

func formatSizeLabel(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	idx := 0
	for v >= 1024 && idx < len(units)-1 {
		v /= 1024
		idx++
	}
	if idx == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", v, units[idx])
}

func parseIntDefault(raw string, fallback int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

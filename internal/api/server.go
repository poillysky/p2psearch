package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/p2psearch/p2psearch/internal/cloud115"
	"github.com/p2psearch/p2psearch/internal/config"
	"github.com/p2psearch/p2psearch/internal/engine"
)

// Server serves the search API and static web UI.
type Server struct {
	Engine  *engine.Engine
	App     *config.App
	Watches *engine.WatchManager
	Jobs    *engine.JobManager
	WebFS   fs.FS

	mu              sync.RWMutex
	rexHubCache     *rexHubSearchCache
	rexHubCacheOnce sync.Once
	jobsOnce        sync.Once
}

func (s *Server) jobManager() *engine.JobManager {
	if s.Jobs != nil {
		return s.Jobs
	}
	s.jobsOnce.Do(func() {
		if s.Engine != nil {
			s.Jobs = engine.NewJobManager(s.Engine, nil)
		}
	})
	return s.Jobs
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/diagnostics", s.handleDiagnostics)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/search/stream", s.handleSearchStream)
	mux.HandleFunc("POST /api/search/stop", s.handleSearchStop)
	mux.HandleFunc("POST /api/search/jobs", s.handleV1JobCreate)
	mux.HandleFunc("GET /api/search/jobs", s.handleV1JobList)
	mux.HandleFunc("GET /api/search/jobs/{id}", s.handleV1JobGet)
	mux.HandleFunc("GET /api/search/jobs/{id}/results", s.handleV1JobResults)
	mux.HandleFunc("GET /api/search/jobs/{id}/stream", s.handleV1JobStream)
	mux.HandleFunc("POST /api/search/jobs/{id}/cancel", s.handleV1JobCancel)
	mux.HandleFunc("POST /api/v1/search/jobs", s.requireAPIKey(s.handleV1JobCreate))
	mux.HandleFunc("GET /api/v1/search/jobs", s.requireAPIKey(s.handleV1JobList))
	mux.HandleFunc("GET /api/v1/search/jobs/{id}", s.requireAPIKey(s.handleV1JobGet))
	mux.HandleFunc("GET /api/v1/search/jobs/{id}/results", s.requireAPIKey(s.handleV1JobResults))
	mux.HandleFunc("GET /api/v1/search/jobs/{id}/stream", s.requireAPIKey(s.handleV1JobStream))
	mux.HandleFunc("POST /api/v1/search/jobs/{id}/cancel", s.requireAPIKey(s.handleV1JobCancel))
	mux.HandleFunc("GET /search", s.handleSearch)
	mux.HandleFunc("GET /api/config", s.handleGetConfig)
	mux.HandleFunc("PUT /api/config", s.handlePutConfig)
	mux.HandleFunc("POST /api/config", s.handlePutConfig)
	mux.HandleFunc("POST /api/probe", s.handleProbe)
	mux.HandleFunc("GET /api/probe", s.handleProbe)
	mux.HandleFunc("POST /api/server-met", s.handleServerMet)
	mux.HandleFunc("GET /api/server-met", s.handleServerMet)
	mux.HandleFunc("GET /api/115/status", s.handle115Status)
	mux.HandleFunc("GET /api/115/folders", s.handle115Folders)
	mux.HandleFunc("POST /api/115/folders", s.handle115Folders)
	mux.HandleFunc("POST /api/115/offline", s.handle115Offline)
	mux.HandleFunc("POST /api/apikey", s.handleAPIKey)
	mux.HandleFunc("GET /api/rexhub/search", s.requireAPIKey(s.handleRexHubSearch))
	mux.HandleFunc("GET /search/scope", s.requireAPIKey(s.handleRexHubSearch))
	mux.HandleFunc("GET /api/rexhub/ping", s.requireAPIKey(s.handleRexHubPing))
	mux.HandleFunc("GET /api/watch", s.handleWatchList)
	mux.HandleFunc("POST /api/watch", s.handleWatchAdd)
	mux.HandleFunc("GET /api/watch/results", s.handleWatchResults)
	mux.HandleFunc("POST /api/watch/run", s.handleWatchRun)
	mux.HandleFunc("POST /api/watch/toggle", s.handleWatchToggle)
	mux.HandleFunc("DELETE /api/watch/{id}", s.handleWatchDelete)

	if s.WebFS != nil {
		mux.HandleFunc("GET /{$}", s.serveWebFile("index.html"))
		mux.HandleFunc("GET /settings", s.serveWebFile("settings.html"))
		mux.HandleFunc("GET /settings.html", s.serveWebFile("settings.html"))
		mux.HandleFunc("GET /settings/{section}", s.serveWebFile("settings.html"))
		mux.HandleFunc("GET /watch", s.serveWebFile("watch.html"))
		mux.HandleFunc("GET /watch.html", s.serveWebFile("watch.html"))
		mux.HandleFunc("GET /assets/logo.svg", s.serveWebFile("assets/logo.svg"))
		mux.HandleFunc("GET /assets/logo.png", s.serveWebFile("assets/logo.png"))
		mux.HandleFunc("GET /assets/logo-192.png", s.serveWebFile("assets/logo-192.png"))
		mux.HandleFunc("GET /ui.js", s.serveWebFile("ui.js"))
		mux.HandleFunc("GET /app.js", s.serveWebFile("app.js"))
		mux.HandleFunc("GET /settings.js", s.serveWebFile("settings.js"))
		mux.HandleFunc("GET /watch.js", s.serveWebFile("watch.js"))
		mux.HandleFunc("GET /style.css", s.serveWebFile("style.css"))
	}
	return withCORS(mux)
}

func (s *Server) serveWebFile(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, s.WebFS, name)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"ready":   s.Engine != nil && s.Engine.Status().Ready,
		"service": "p2psearch",
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if s.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine not started"})
		return
	}
	writeJSON(w, http.StatusOK, s.Engine.Status())
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.App == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "config unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, s.App.Public())
}

func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.App == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "config unavailable"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body failed"})
		return
	}
	var req config.UpdateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}

	before := *s.App
	s.App.ApplyUpdate(req)
	if err := s.App.Save(); err != nil {
		*s.App = before
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	applied, needRestart := s.Engine.ApplyLive(before)
	view := s.App.Public()
	view.RestartRequired = len(needRestart) > 0
	view.Applied = applied
	view.NeedRestart = needRestart
	if view.RestartRequired {
		view.Note = "已保存并热更新部分设置；以下项仍需重启进程：" + strings.Join(needRestart, "、")
	} else if len(applied) > 0 {
		view.Note = "已保存并立即生效：" + strings.Join(applied, "、")
	} else {
		view.Note = "已保存。"
	}
	writeJSON(w, http.StatusOK, view)
}

// parseSearchQuery reads the parameters shared by the buffered and streaming
// search endpoints.
func (s *Server) parseSearchQuery(r *http.Request) (string, engine.SearchOpts) {
	q := r.URL.Query()
	query := q.Get("q")
	if query == "" {
		query = q.Get("query")
	}

	opts := engine.SearchOpts{
		Wait: 15 * time.Second,
		Mode: engine.ParseSearchMode(q.Get("mode")),
	}
	s.mu.RLock()
	if s.App != nil && s.App.DefaultWait > 0 {
		opts.Wait = s.App.DefaultWait
	}
	s.mu.RUnlock()

	if v := q.Get("wait"); v != "" {
		if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
			opts.Wait = time.Duration(sec) * time.Second
		}
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			opts.Limit = n
		}
	}
	if v := q.Get("min_size"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			opts.MinSize = n
		}
	}
	if v := q.Get("max_size"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			opts.MaxSize = n
		}
	}
	if v := q.Get("min_sources"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.MinSources = n
		}
	}
	if v := q.Get("min_complete_sources"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.MinCompleteSources = n
		}
	}
	opts.FileType = strings.TrimSpace(q.Get("file_type"))
	opts.Extension = strings.TrimSpace(q.Get("extension"))
	if v := strings.ToLower(strings.TrimSpace(q.Get("strict"))); v == "1" || v == "true" || v == "yes" {
		opts.Strict = true
	}
	return strings.TrimSpace(query), opts
}

// searchErrorCode maps engine errors onto HTTP status codes.
func searchErrorCode(err error) int {
	switch {
	case errors.Is(err, engine.ErrEmptyQuery), errors.Is(err, engine.ErrQueryTooLong):
		return http.StatusBadRequest
	case errors.Is(err, engine.ErrModeUnavailable):
		return http.StatusBadRequest
	case errors.Is(err, engine.ErrBusy):
		return http.StatusConflict
	case errors.Is(err, engine.ErrJobNotFound):
		return http.StatusNotFound
	case errors.Is(err, engine.ErrQueueFull):
		return http.StatusTooManyRequests
	case errors.Is(err, engine.ErrNotReady):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if s.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine not started"})
		return
	}
	query, opts := s.parseSearchQuery(r)

	resp, err := s.runSyncSearch(r.Context(), query, opts, "legacy-sync")
	if err != nil {
		writeJSON(w, searchErrorCode(err), map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSearchStop(w http.ResponseWriter, r *http.Request) {
	if s.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine not started"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = strings.TrimSpace(r.URL.Query().Get("id"))
	}
	jm := s.jobManager()
	if jm == nil {
		writeJSON(w, http.StatusOK, map[string]any{"stopped": s.Engine.CancelSearch()})
		return
	}
	if id != "" {
		_, stopped := jm.CancelJob(id)
		writeJSON(w, http.StatusOK, map[string]any{"stopped": stopped, "job_id": id})
		return
	}
	activeID, stopped := jm.CancelActive()
	writeJSON(w, http.StatusOK, map[string]any{"stopped": stopped, "job_id": activeID})
}

func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	if s.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine not started"})
		return
	}
	writeJSON(w, http.StatusOK, s.Engine.Diagnostics())
}

// handleSearchStream serves the same query as handleSearch but pushes partial
// results over Server-Sent Events while the search is still running. Events:
//
//	open    — once, echoes the accepted query parameters
//	results — a delta of newly found hits plus running totals
//	done    — once, the authoritative SearchResponse
//	error   — once, when the search could not be started
//
// Clients that cannot stream transparently fall back to handleSearch.
func (s *Server) handleSearchStream(w http.ResponseWriter, r *http.Request) {
	if s.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine not started"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.handleSearch(w, r)
		return
	}
	query, opts := s.parseSearchQuery(r)
	if query == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": engine.ErrEmptyQuery.Error()})
		return
	}
	jm := s.jobManager()
	if jm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": engine.ErrNotReady.Error()})
		return
	}
	summary, err := jm.CreateJob(jobRequestFromOpts(query, opts), "legacy-stream")
	if err != nil {
		writeJSON(w, searchErrorCode(err), map[string]string{"error": err.Error()})
		return
	}
	sub, err := jm.Subscribe(summary.ID)
	if err != nil {
		writeJSON(w, searchErrorCode(err), map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	// Tell reverse proxies (nginx) not to buffer the stream.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	send := func(event string, payload any) error {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	if err := send("open", map[string]any{
		"job_id":   sub.JobID,
		"query":    sub.Query,
		"mode":     sub.Mode,
		"wait_sec": sub.WaitSec,
		"limit":    sub.Limit,
	}); err != nil {
		return
	}
	if len(sub.Results) > 0 {
		_ = send("results", engine.SearchProgress{
			Query:     sub.Query,
			Phase:     sub.Phase,
			Delta:     sub.Results,
			Count:     sub.Count,
			Limit:     sub.Limit,
			ElapsedMs: sub.ElapsedMs,
		})
	}
	if sub.Finished {
		if sub.Err != nil {
			_ = send("error", map[string]any{"error": sub.Err.Error(), "status": searchErrorCode(sub.Err)})
			return
		}
		if sub.Response != nil {
			_ = send("done", *sub.Response)
		}
		return
	}
	defer func() {
		sub.Unsubscribe()
		if sub.Source == "legacy-stream" {
			jm.CancelIfUnwatched(sub.JobID)
		}
	}()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-sub.Events:
			if !ok {
				return
			}
			switch ev.Type {
			case "progress":
				if ev.Progress != nil {
					if err := send("results", *ev.Progress); err != nil {
						return
					}
				}
			case "done":
				if ev.Status == engine.JobFailed {
					_ = send("error", map[string]any{"error": ev.Error, "status": searchErrorCode(ev.Err)})
					return
				}
				if ev.Response != nil {
					_ = send("done", *ev.Response)
				}
				return
			}
		}
	}
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	if s.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine not started"})
		return
	}
	var req engine.ProbeRequest
	if r.Method == http.MethodPost && r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body failed"})
			return
		}
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
				return
			}
		}
	}
	// Fall back to saved config when lists are empty (GET or blank POST).
	s.mu.RLock()
	if s.App != nil {
		if len(req.Servers) == 0 {
			req.Servers = append([]string(nil), s.App.Servers...)
		}
		if len(req.ServerMetURLs) == 0 {
			req.ServerMetURLs = append([]string(nil), s.App.ServerMetURLs...)
		}
		if len(req.NodesDatURLs) == 0 {
			req.NodesDatURLs = append([]string(nil), s.App.NodesDatURLs...)
		}
	}
	s.mu.RUnlock()

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, s.Engine.ProbeSources(ctx, req))
}

func (s *Server) handleServerMet(w http.ResponseWriter, r *http.Request) {
	if s.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "engine not started"})
		return
	}
	var urls []string
	limit := 0
	if r.Method == http.MethodPost && r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body failed"})
			return
		}
		if len(body) > 0 {
			var req struct {
				ServerMetURLs []string `json:"server_met_urls"`
				Limit         int      `json:"limit"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
				return
			}
			urls = req.ServerMetURLs
			limit = req.Limit
		}
	}
	s.mu.RLock()
	if s.App != nil && len(urls) == 0 {
		urls = append([]string(nil), s.App.ServerMetURLs...)
	}
	s.mu.RUnlock()
	// limit <= 0: return all ranked entries.
	writeJSON(w, http.StatusOK, s.Engine.ListServerMetAddresses(urls, limit))
}

func (s *Server) handle115Status(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	if s.App == nil {
		s.mu.RUnlock()
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "config unavailable"})
		return
	}
	cfg := s.App.Offline115
	s.mu.RUnlock()

	st := cfg.PublicStatus()
	if st.Configured && strings.TrimSpace(cfg.WPPathName) == "" {
		if list, err := cloud115.ListFolders(cfg, "", st.WPPathID); err == nil {
			st.WPPathName = cloud115.PathLabel(list.Path)
			s.mu.Lock()
			if s.App != nil && s.App.Offline115.WPPathID == st.WPPathID && strings.TrimSpace(s.App.Offline115.WPPathName) == "" {
				s.App.Offline115.WPPathName = st.WPPathName
				_ = s.App.Save()
			}
			s.mu.Unlock()
		}
	}
	if strings.TrimSpace(st.WPPathName) == "" {
		if st.WPPathID == "0" {
			st.WPPathName = "根目录"
		} else {
			st.WPPathName = "文件夹 " + st.WPPathID
		}
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handle115Folders(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	cfg := cloud115.Config{}
	if s.App != nil {
		cfg = s.App.Offline115
	}
	s.mu.RUnlock()

	cid := strings.TrimSpace(r.URL.Query().Get("cid"))
	cookie := ""
	if r.Method == http.MethodPost && r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body failed"})
			return
		}
		if len(body) > 0 {
			var req struct {
				CID    string `json:"cid"`
				Cookie string `json:"cookie"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
				return
			}
			if strings.TrimSpace(req.CID) != "" {
				cid = strings.TrimSpace(req.CID)
			}
			cookie = strings.TrimSpace(req.Cookie)
		}
	}
	list, err := cloud115.ListFolders(cfg, cookie, cid)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handle115Offline(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	cfg := cloud115.Config{}
	if s.App != nil {
		cfg = s.App.Offline115
	}
	s.mu.RUnlock()

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body failed"})
		return
	}
	var req struct {
		URLs     []string `json:"urls"`
		URL      string   `json:"url"`
		WPPathID string   `json:"wp_path_id"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
	}
	urls := append([]string(nil), req.URLs...)
	if u := strings.TrimSpace(req.URL); u != "" {
		urls = append(urls, u)
	}
	if path := strings.TrimSpace(req.WPPathID); path != "" {
		cfg.WPPathID = path
	}

	results, err := cloud115.AddOfflineTasks(cfg, urls)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	okN := 0
	for _, item := range results {
		if item.OK {
			okN++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         okN == len(results) && len(results) > 0,
		"ok_count":   okN,
		"count":      len(results),
		"wp_path_id": cfg.WPPathID,
		"results":    results,
	})
}

func (s *Server) handleWatchList(w http.ResponseWriter, r *http.Request) {
	if s.Watches == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "watch manager not started"})
		return
	}
	list := s.Watches.List()
	if list == nil {
		list = []engine.WatchSummary{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"watches": list, "count": len(list)})
}

func (s *Server) handleWatchAdd(w http.ResponseWriter, r *http.Request) {
	if s.Watches == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "watch manager not started"})
		return
	}
	var req struct {
		Query       string `json:"query"`
		Mode        string `json:"mode"`
		IntervalSec int    `json:"interval_sec"`
		WaitSec     int    `json:"wait_sec"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	summary, err := s.Watches.Add(req.Query, req.Mode, req.IntervalSec, req.WaitSec)
	if err != nil {
		writeJSON(w, searchErrorCode(err), map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleWatchResults(w http.ResponseWriter, r *http.Request) {
	if s.Watches == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "watch manager not started"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is required"})
		return
	}
	results, ok := s.Watches.GetResults(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": engine.ErrWatchNotFound.Error()})
		return
	}
	if results == nil {
		results = []engine.Result{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"count":   len(results),
		"results": results,
	})
}

func (s *Server) handleWatchRun(w http.ResponseWriter, r *http.Request) {
	if s.Watches == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "watch manager not started"})
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	if err := s.Watches.Trigger(strings.TrimSpace(req.ID)); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleWatchToggle(w http.ResponseWriter, r *http.Request) {
	if s.Watches == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "watch manager not started"})
		return
	}
	var req struct {
		ID      string `json:"id"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
		return
	}
	summary, err := s.Watches.Toggle(strings.TrimSpace(req.ID), req.Enabled)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleWatchDelete(w http.ResponseWriter, r *http.Request) {
	if s.Watches == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "watch manager not started"})
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.Watches.Delete(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, PUT, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

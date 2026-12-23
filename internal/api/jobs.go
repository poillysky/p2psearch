package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/p2psearch/p2psearch/internal/engine"
)

func jobRequestFromOpts(query string, opts engine.SearchOpts) engine.JobRequest {
	return engine.JobRequest{
		Query:              query,
		Mode:               string(opts.Mode),
		WaitSec:            int(opts.Wait / time.Second),
		Limit:              opts.Limit,
		MinSize:            opts.MinSize,
		MaxSize:            opts.MaxSize,
		MinSources:         opts.MinSources,
		MinCompleteSources: opts.MinCompleteSources,
		FileType:           opts.FileType,
		Extension:          opts.Extension,
		Strict:             opts.Strict,
	}
}

// runSyncSearch submits a search job and waits for its result. Every API
// caller shares the same FIFO queue instead of colliding on the engine slot.
func (s *Server) runSyncSearch(ctx context.Context, query string, opts engine.SearchOpts, source string) (engine.SearchResponse, error) {
	jm := s.jobManager()
	if jm == nil {
		return engine.SearchResponse{}, engine.ErrNotReady
	}
	if ctx == nil {
		ctx = context.Background()
	}
	summary, err := jm.CreateJob(jobRequestFromOpts(query, opts), source)
	if err != nil {
		return engine.SearchResponse{}, err
	}
	return jm.Wait(ctx, summary.ID, true)
}

type jobCreatePayload struct {
	Query              string `json:"query"`
	Q                  string `json:"q"`
	Mode               string `json:"mode"`
	WaitSec            int    `json:"wait_sec"`
	Wait               int    `json:"wait"`
	Limit              int    `json:"limit"`
	MinSize            int64  `json:"min_size"`
	MaxSize            int64  `json:"max_size"`
	MinSources         int    `json:"min_sources"`
	MinCompleteSources int    `json:"min_complete_sources"`
	FileType           string `json:"file_type"`
	Extension          string `json:"extension"`
	Strict             *bool  `json:"strict"`
}

func parseJobRequest(r *http.Request) engine.JobRequest {
	req := engine.JobRequest{}
	if r.Body != nil && strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		var payload jobCreatePayload
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&payload); err == nil {
			req.Query = payload.Query
			if strings.TrimSpace(req.Query) == "" {
				req.Query = payload.Q
			}
			req.Mode = payload.Mode
			req.WaitSec = payload.WaitSec
			if req.WaitSec <= 0 {
				req.WaitSec = payload.Wait
			}
			req.Limit = payload.Limit
			req.MinSize = payload.MinSize
			req.MaxSize = payload.MaxSize
			req.MinSources = payload.MinSources
			req.MinCompleteSources = payload.MinCompleteSources
			req.FileType = payload.FileType
			req.Extension = payload.Extension
			if payload.Strict != nil {
				req.Strict = *payload.Strict
			}
		}
	}
	q := r.URL.Query()
	if strings.TrimSpace(req.Query) == "" {
		req.Query = q.Get("query")
		if strings.TrimSpace(req.Query) == "" {
			req.Query = q.Get("q")
		}
		if strings.TrimSpace(req.Query) == "" {
			req.Query = q.Get("keyword")
		}
	}
	if req.Mode == "" {
		req.Mode = q.Get("mode")
	}
	if req.WaitSec <= 0 {
		req.WaitSec = parseIntDefault(q.Get("wait_sec"), parseIntDefault(q.Get("wait"), 0))
	}
	if req.Limit <= 0 {
		req.Limit = parseIntDefault(q.Get("limit"), 0)
	}
	if req.MinSize <= 0 {
		req.MinSize = parseInt64Default(q.Get("min_size"), 0)
	}
	if req.MaxSize <= 0 {
		req.MaxSize = parseInt64Default(q.Get("max_size"), 0)
	}
	if req.MinSources <= 0 {
		req.MinSources = parseIntDefault(q.Get("min_sources"), 0)
	}
	if req.MinCompleteSources <= 0 {
		req.MinCompleteSources = parseIntDefault(q.Get("min_complete_sources"), 0)
	}
	if req.FileType == "" {
		req.FileType = q.Get("file_type")
	}
	if req.Extension == "" {
		req.Extension = q.Get("extension")
	}
	if !req.Strict {
		req.Strict = parseBoolDefault(q.Get("strict"), false)
	}
	return req
}

func parseInt64Default(v string, def int64) int64 {
	if strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return def
	}
	return n
}

func parseBoolDefault(v string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func (s *Server) handleV1JobCreate(w http.ResponseWriter, r *http.Request) {
	jm := s.jobManager()
	if jm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": engine.ErrNotReady.Error()})
		return
	}
	req := parseJobRequest(r)
	source := "web"
	if strings.HasPrefix(r.URL.Path, "/api/v1/") {
		source = "api"
	}
	summary, err := jm.CreateJob(req, source)
	if err != nil {
		writeJSON(w, searchErrorCode(err), map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Location", "/api/v1/search/jobs/"+summary.ID)
	writeJSON(w, http.StatusAccepted, summary)
}

func (s *Server) handleV1JobList(w http.ResponseWriter, r *http.Request) {
	jm := s.jobManager()
	if jm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": engine.ErrNotReady.Error()})
		return
	}
	q := r.URL.Query()
	limit := parseIntDefault(q.Get("limit"), 50)
	query := q.Get("query")
	if query == "" {
		query = q.Get("q")
	}
	jobs := jm.ListJobsFiltered(limit, q.Get("status"), query)
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "count": len(jobs)})
}

func (s *Server) handleV1JobGet(w http.ResponseWriter, r *http.Request) {
	jm := s.jobManager()
	if jm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": engine.ErrNotReady.Error()})
		return
	}
	id := r.PathValue("id")
	summary, ok := jm.GetJob(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": engine.ErrJobNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleV1JobResults(w http.ResponseWriter, r *http.Request) {
	jm := s.jobManager()
	if jm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": engine.ErrNotReady.Error()})
		return
	}
	view, ok := jm.GetResults(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": engine.ErrJobNotFound.Error()})
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleV1JobCancel(w http.ResponseWriter, r *http.Request) {
	jm := s.jobManager()
	if jm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": engine.ErrNotReady.Error()})
		return
	}
	id := r.PathValue("id")
	summary, ok := jm.CancelJob(id)
	if !ok {
		if _, exists := jm.GetJob(id); !exists {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": engine.ErrJobNotFound.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"canceled": false, "job": summary})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"canceled": true, "job": summary})
}

func (s *Server) handleV1JobStream(w http.ResponseWriter, r *http.Request) {
	jm := s.jobManager()
	if jm == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": engine.ErrNotReady.Error()})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	sub, err := jm.Subscribe(r.PathValue("id"))
	if err != nil {
		writeJSON(w, searchErrorCode(err), map[string]string{"error": err.Error()})
		return
	}
	if !sub.Finished {
		defer sub.Unsubscribe()
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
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

	_ = send("open", map[string]any{
		"job_id":   sub.JobID,
		"query":    sub.Query,
		"mode":     sub.Mode,
		"status":   sub.Status,
		"wait_sec": sub.WaitSec,
		"limit":    sub.Limit,
	})
	if len(sub.Results) > 0 {
		_ = send("progress", map[string]any{
			"job_id":     sub.JobID,
			"status":     sub.Status,
			"phase":      sub.Phase,
			"delta":      sub.Results,
			"count":      sub.Count,
			"limit":      sub.Limit,
			"elapsed_ms": sub.ElapsedMs,
		})
	}
	if sub.Finished {
		sendV1Done(send, sub.JobID, sub.Status, sub.Response, sub.Err, sub.Results, sub.Query, sub.Mode, sub.Limit)
		return
	}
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
				if ev.Progress == nil {
					continue
				}
				p := ev.Progress
				if err := send("progress", map[string]any{
					"job_id":     ev.JobID,
					"status":     ev.Status,
					"phase":      p.Phase,
					"delta":      p.Delta,
					"count":      p.Count,
					"limit":      p.Limit,
					"elapsed_ms": p.ElapsedMs,
					"strategy":   p.Strategy,
					"failover":   p.Failover,
				}); err != nil {
					return
				}
			case "done":
				if ev.Status == engine.JobFailed {
					_ = send("error", map[string]any{
						"job_id": ev.JobID,
						"status": ev.Status,
						"error":  ev.Error,
						"code":   searchErrorCode(ev.Err),
					})
					return
				}
				var resp *engine.SearchResponse
				var results []engine.Result
				query, mode, limit := sub.Query, sub.Mode, sub.Limit
				if ev.Response != nil {
					resp = ev.Response
					results = resp.Results
					query, mode, limit = resp.Query, resp.Mode, resp.Limit
				}
				sendV1Done(send, ev.JobID, ev.Status, resp, ev.Err, results, query, mode, limit)
				return
			}
		}
	}
}

func sendV1Done(send func(string, any) error, jobID string, status engine.JobStatus, resp *engine.SearchResponse, err error, results []engine.Result, query, mode string, limit int) {
	if err != nil {
		_ = send("error", map[string]any{
			"job_id": jobID,
			"status": status,
			"error":  err.Error(),
			"code":   searchErrorCode(err),
		})
		return
	}
	if resp == nil {
		resp = &engine.SearchResponse{
			Query:   query,
			Mode:    mode,
			State:   "STOPPED",
			Count:   len(results),
			Limit:   limit,
			Results: results,
		}
	}
	_ = send("done", map[string]any{
		"job_id":   jobID,
		"status":   status,
		"response": resp,
	})
}

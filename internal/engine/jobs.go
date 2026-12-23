package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	ErrJobNotFound = errors.New("search job not found")
	ErrQueueFull   = errors.New("search queue is full")
)

type JobStatus string

const (
	JobQueued   JobStatus = "queued"
	JobRunning  JobStatus = "running"
	JobDone     JobStatus = "done"
	JobCanceled JobStatus = "canceled"
	JobFailed   JobStatus = "failed"
)

const (
	jobTTL              = 15 * time.Minute
	jobMaxEntries       = 60
	jobMaxQueue         = 32
	jobMaxStoredResults = 5000
)

// JobRequest is the API-level search request stored on a job.
type JobRequest struct {
	Query              string `json:"query"`
	Mode               string `json:"mode"`
	WaitSec            int    `json:"wait_sec"`
	Limit              int    `json:"limit"`
	MinSize            int64  `json:"min_size"`
	MaxSize            int64  `json:"max_size"`
	MinSources         int    `json:"min_sources"`
	MinCompleteSources int    `json:"min_complete_sources"`
	FileType           string `json:"file_type"`
	Extension          string `json:"extension"`
	Strict             bool   `json:"strict"`
}

// JobSummary is the metadata view of a search job (without result rows).
type JobSummary struct {
	ID          string             `json:"id"`
	Query       string             `json:"query"`
	Mode        string             `json:"mode"`
	Source      string             `json:"source,omitempty"`
	Status      JobStatus          `json:"status"`
	WaitSec     int                `json:"wait_sec"`
	Limit       int                `json:"limit"`
	Count       int                `json:"count"`
	Phase       string             `json:"phase,omitempty"`
	Strategy    string             `json:"strategy,omitempty"`
	Failover    bool               `json:"failover,omitempty"`
	CreatedAt   time.Time          `json:"created_at"`
	StartedAt   *time.Time         `json:"started_at,omitempty"`
	FinishedAt  *time.Time         `json:"finished_at,omitempty"`
	ElapsedMs   int64              `json:"elapsed_ms"`
	Error       string             `json:"error,omitempty"`
	Truncated   bool               `json:"truncated,omitempty"`
	Diagnostics *SearchDiagnostics `json:"diagnostics,omitempty"`
	Links       map[string]string  `json:"links,omitempty"`
}

// JobResultView is returned by the job results endpoint.
type JobResultView struct {
	JobID     string    `json:"job_id"`
	Status    JobStatus `json:"status"`
	Count     int       `json:"count"`
	ElapsedMs int64     `json:"elapsed_ms"`
	Results   []Result  `json:"results"`
	Truncated bool      `json:"truncated,omitempty"`
	Error     string    `json:"error,omitempty"`
}

// JobEvent is delivered to SSE subscribers.
type JobEvent struct {
	Type     string          `json:"type"` // progress | done
	JobID    string          `json:"job_id"`
	Status   JobStatus       `json:"status"`
	Progress *SearchProgress `json:"progress,omitempty"`
	Response *SearchResponse `json:"response,omitempty"`
	Error    string          `json:"error,omitempty"`
	Err      error           `json:"-"`
}

// JobSubscription is a replayable SSE subscription to one job.
type JobSubscription struct {
	JobID       string
	Source      string
	Status      JobStatus
	Query       string
	Mode        string
	WaitSec     int
	Limit       int
	Count       int
	Phase       string
	ElapsedMs   int64
	Results     []Result
	Finished    bool
	Response    *SearchResponse
	Err         error
	Events      <-chan JobEvent
	Unsubscribe func()
}

type searchJob struct {
	id          string
	query       string
	mode        SearchMode
	opts        SearchOpts
	source      string
	fingerprint string
	status      JobStatus
	createdAt   time.Time
	startedAt   *time.Time
	finishedAt  *time.Time
	elapsedMs   int64
	count       int
	phase       string
	strategy    string
	failover    bool
	errText     string
	err         error
	diagnostics *SearchDiagnostics
	truncated   bool
	results     []Result
	response    *SearchResponse
	ctx         context.Context
	cancel      context.CancelFunc
	canceled    bool
	doneCh      chan struct{}
	doneClosed  bool
	waiters     int
	subs        map[chan JobEvent]struct{}
}

// JobManager serializes searches through the single engine search slot, queues
// foreground requests FIFO, deduplicates identical in-flight jobs and exposes
// replayable job events for REST/SSE clients.
type JobManager struct {
	engine *Engine
	log    *slog.Logger

	mu     sync.Mutex
	jobs   map[string]*searchJob
	order  []string
	queue  []string
	active string

	wakeCh chan struct{}
	stopCh chan struct{}
	wg     sync.WaitGroup
}

func NewJobManager(eng *Engine, log *slog.Logger) *JobManager {
	if log == nil {
		log = slog.Default()
	}
	m := &JobManager{
		engine: eng,
		log:    log,
		jobs:   make(map[string]*searchJob),
		wakeCh: make(chan struct{}, 1),
		stopCh: make(chan struct{}),
	}
	m.wg.Add(1)
	go m.loop()
	return m
}

func (m *JobManager) Close() {
	if m == nil {
		return
	}
	select {
	case <-m.stopCh:
		return
	default:
		close(m.stopCh)
	}
	m.mu.Lock()
	for _, j := range m.jobs {
		if j.cancel != nil {
			j.cancel()
		}
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *JobManager) signal() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *JobManager) loop() {
	defer m.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.mu.Lock()
			m.pruneLocked(time.Now())
			m.mu.Unlock()
			continue
		case <-m.wakeCh:
		}
		for {
			select {
			case <-m.stopCh:
				return
			default:
			}
			id, ok := m.popQueue()
			if !ok {
				break
			}
			m.runJob(id)
		}
	}
}

func (m *JobManager) popQueue() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for len(m.queue) > 0 {
		id := m.queue[0]
		m.queue = m.queue[1:]
		j := m.jobs[id]
		if j == nil || j.status != JobQueued {
			continue
		}
		m.active = id
		return id, true
	}
	return "", false
}

func newJobID() string {
	buf := make([]byte, 5)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("job_%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("job_%d_%s", time.Now().UnixMilli(), hex.EncodeToString(buf))
}

func jobFingerprint(query string, opts SearchOpts) string {
	return fmt.Sprintf("%s|%s|%d|%d|%d|%d|%d|%s|%s|%t",
		strings.ToLower(query), string(opts.Mode), int(opts.Wait/time.Second), opts.Limit,
		opts.MinSize, opts.MaxSize, opts.MinSources+opts.MinCompleteSources*100000,
		strings.ToLower(opts.FileType), strings.ToLower(opts.Extension), opts.Strict)
}

func (m *JobManager) CreateJob(req JobRequest, source string) (JobSummary, error) {
	if m == nil || m.engine == nil {
		return JobSummary{}, ErrNotReady
	}
	query := NormalizeQuery(req.Query)
	if query == "" {
		return JobSummary{}, ErrEmptyQuery
	}
	if utf8.RuneCountInString(query) > maxQueryRunes {
		return JobSummary{}, ErrQueryTooLong
	}
	mode := ParseSearchMode(req.Mode)
	if scopeForMode(mode, m.engine.app.EnableKAD) == 0 {
		return JobSummary{}, fmt.Errorf("%w: KAD 未启用", ErrModeUnavailable)
	}
	waitSec := req.WaitSec
	if waitSec <= 0 {
		if m.engine.app != nil && m.engine.app.DefaultWait > 0 {
			waitSec = int(m.engine.app.DefaultWait / time.Second)
		}
		if waitSec <= 0 {
			waitSec = 15
		}
	}
	if waitSec > 300 {
		waitSec = 300
	}
	limit := m.engine.app.ClampLimit(req.Limit)
	opts := SearchOpts{
		Wait:               time.Duration(waitSec) * time.Second,
		Limit:              limit,
		Mode:               mode,
		MinSize:            req.MinSize,
		MaxSize:            req.MaxSize,
		MinSources:         req.MinSources,
		MinCompleteSources: req.MinCompleteSources,
		FileType:           strings.TrimSpace(req.FileType),
		Extension:          strings.TrimSpace(req.Extension),
		Strict:             req.Strict,
	}
	fp := jobFingerprint(query, opts)
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(now)
	if source == "web" {
		// The web UI is a single active search: starting a new search cancels
		// any previous web search so the new one runs immediately instead of
		// waiting behind a long-running tab.
		for _, j := range m.jobs {
			if j.source == "web" && (j.status == JobQueued || j.status == JobRunning) {
				m.cancelLocked(j)
			}
		}
	}
	if source != "web" {
		for _, j := range m.jobs {
			if j.source == source && (j.status == JobQueued || j.status == JobRunning) && j.fingerprint == fp {
				return m.summaryLocked(j), nil
			}
		}
	}
	queued := 0
	for _, j := range m.jobs {
		if j.status == JobQueued {
			queued++
		}
	}
	if queued >= jobMaxQueue {
		return JobSummary{}, ErrQueueFull
	}
	id := newJobID()
	ctx, cancel := context.WithCancel(context.Background())
	j := &searchJob{
		id:          id,
		query:       query,
		mode:        mode,
		opts:        opts,
		source:      source,
		fingerprint: fp,
		status:      JobQueued,
		createdAt:   now,
		ctx:         ctx,
		cancel:      cancel,
		doneCh:      make(chan struct{}),
		subs:        make(map[chan JobEvent]struct{}),
	}
	m.jobs[id] = j
	m.order = append(m.order, id)
	m.queue = append(m.queue, id)
	m.signal()
	return m.summaryLocked(j), nil
}

func (m *JobManager) GetJob(id string) (JobSummary, bool) {
	if m == nil {
		return JobSummary{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(time.Now())
	j, ok := m.jobs[id]
	if !ok {
		return JobSummary{}, false
	}
	return m.summaryLocked(j), true
}

func (m *JobManager) GetResults(id string) (JobResultView, bool) {
	if m == nil {
		return JobResultView{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(time.Now())
	j, ok := m.jobs[id]
	if !ok {
		return JobResultView{}, false
	}
	return JobResultView{
		JobID:     j.id,
		Status:    j.status,
		Count:     j.count,
		ElapsedMs: j.elapsedMs,
		Results:   append([]Result(nil), j.results...),
		Truncated: j.truncated,
		Error:     j.errText,
	}, true
}

func (m *JobManager) ListJobs(limit int) []JobSummary {
	return m.ListJobsFiltered(limit, "", "")
}

func (m *JobManager) ListJobsFiltered(limit int, status, query string) []JobSummary {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(time.Now())
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	status = strings.ToLower(strings.TrimSpace(status))
	query = strings.ToLower(strings.TrimSpace(query))
	out := make([]JobSummary, 0, limit)
	for i := len(m.order) - 1; i >= 0 && len(out) < limit; i-- {
		j := m.jobs[m.order[i]]
		if j == nil {
			continue
		}
		if status != "" && string(j.status) != status {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(j.query), query) {
			continue
		}
		out = append(out, m.summaryLocked(j))
	}
	return out
}

func (m *JobManager) CancelJob(id string) (JobSummary, bool) {
	if m == nil {
		return JobSummary{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return JobSummary{}, false
	}
	return m.cancelLocked(j)
}

// CancelIfUnwatched cancels a job only when no SSE subscriber is still
// attached, so a legacy client hanging up cannot kill a shared search.
func (m *JobManager) CancelIfUnwatched(id string) (JobSummary, bool) {
	if m == nil {
		return JobSummary{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return JobSummary{}, false
	}
	if len(j.subs) > 0 {
		return m.summaryLocked(j), false
	}
	return m.cancelLocked(j)
}

func (m *JobManager) cancelLocked(j *searchJob) (JobSummary, bool) {
	switch j.status {
	case JobQueued:
		j.status = JobCanceled
		j.canceled = true
		now := time.Now()
		j.finishedAt = &now
		j.phase = ""
		m.removeFromQueueLocked(j.id)
		if j.cancel != nil {
			j.cancel()
		}
		resp := &SearchResponse{
			Query:   j.query,
			State:   "STOPPED",
			Count:   0,
			Limit:   j.opts.Limit,
			Results: []Result{},
			Mode:    string(j.mode),
		}
		j.response = resp
		m.finishLocked(j)
		return m.summaryLocked(j), true
	case JobRunning:
		j.canceled = true
		if j.cancel != nil {
			j.cancel()
		}
		return m.summaryLocked(j), true
	default:
		return m.summaryLocked(j), false
	}
}

// CancelActive cancels the currently running foreground job.
func (m *JobManager) CancelActive() (string, bool) {
	if m == nil {
		return "", false
	}
	m.mu.Lock()
	id := m.active
	if id == "" {
		m.mu.Unlock()
		return "", false
	}
	j := m.jobs[id]
	if j == nil || j.status != JobRunning {
		m.mu.Unlock()
		return "", false
	}
	j.canceled = true
	cancel := j.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return id, true
}

func (m *JobManager) removeFromQueueLocked(id string) {
	for i, qid := range m.queue {
		if qid == id {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			return
		}
	}
}

func (m *JobManager) runJob(id string) {
	m.mu.Lock()
	j := m.jobs[id]
	if j == nil || j.status != JobQueued {
		if m.active == id {
			m.active = ""
		}
		m.mu.Unlock()
		return
	}
	j.status = JobRunning
	now := time.Now()
	j.startedAt = &now
	query := j.query
	opts := j.opts
	ctx := j.ctx
	m.mu.Unlock()

	emit := func(p SearchProgress) error {
		m.handleProgress(id, p)
		return nil
	}
	resp, err := m.engine.SearchStream(ctx, query, opts, emit)
	m.finishJob(id, resp, err)
}

func (m *JobManager) handleProgress(id string, p SearchProgress) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil || j.status != JobRunning {
		return
	}
	if len(p.Delta) > 0 {
		remaining := jobMaxStoredResults - len(j.results)
		if remaining > 0 {
			delta := p.Delta
			if len(delta) > remaining {
				delta = delta[:remaining]
				j.truncated = true
			}
			j.results = append(j.results, delta...)
			p.Delta = append([]Result(nil), delta...)
		} else {
			j.truncated = true
			p.Delta = nil
		}
	}
	j.count = p.Count
	if j.truncated {
		j.count = len(j.results)
		p.Count = j.count
	}
	j.elapsedMs = p.ElapsedMs
	j.phase = p.Phase
	j.strategy = p.Strategy
	j.failover = p.Failover
	ev := JobEvent{Type: "progress", JobID: id, Status: j.status, Progress: &p}
	m.broadcastLocked(j, ev)
}

func (m *JobManager) finishJob(id string, resp SearchResponse, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return
	}
	now := time.Now()
	j.finishedAt = &now
	if m.active == id {
		m.active = ""
	}
	canceled := j.canceled || j.ctx.Err() != nil || errors.Is(err, context.Canceled)
	if err != nil && !canceled {
		j.status = JobFailed
		j.errText = err.Error()
		j.err = err
		j.phase = ""
		m.finishLocked(j)
		return
	}
	if canceled {
		j.status = JobCanceled
		resp.State = "STOPPED"
		if resp.Query == "" {
			resp.Query = j.query
		}
		if resp.Mode == "" {
			resp.Mode = string(j.mode)
		}
		if resp.Limit == 0 {
			resp.Limit = j.opts.Limit
		}
		if len(resp.Results) == 0 && len(j.results) > 0 {
			resp.Results = append([]Result(nil), j.results...)
		}
		resp.Results, j.truncated = trimJobResults(resp.Results, j.truncated)
		resp.Count = len(resp.Results)
		j.results = append([]Result(nil), resp.Results...)
		j.count = len(j.results)
		j.elapsedMs = resp.ElapsedMs
		j.diagnostics = resp.Diagnostics
		j.strategy = resp.Strategy
		j.failover = resp.Failover
		j.phase = ""
		j.errText = ""
		j.response = &resp
		m.finishLocked(j)
		return
	}
	j.status = JobDone
	resp.Results, j.truncated = trimJobResults(resp.Results, j.truncated)
	resp.Count = len(resp.Results)
	j.results = append([]Result(nil), resp.Results...)
	j.count = len(j.results)
	j.elapsedMs = resp.ElapsedMs
	j.diagnostics = resp.Diagnostics
	j.strategy = resp.Strategy
	j.failover = resp.Failover
	j.phase = ""
	j.errText = ""
	j.response = &resp
	m.finishLocked(j)
}

func (m *JobManager) finishLocked(j *searchJob) {
	if !j.doneClosed {
		close(j.doneCh)
		j.doneClosed = true
	}
	ev := JobEvent{
		Type:     "done",
		JobID:    j.id,
		Status:   j.status,
		Response: j.response,
		Error:    j.errText,
		Err:      j.err,
	}
	m.broadcastLocked(j, ev)
}

func (m *JobManager) broadcastLocked(j *searchJob, ev JobEvent) {
	for ch := range j.subs {
		select {
		case ch <- ev:
		default:
			if ev.Type == "done" {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- ev:
				default:
				}
			}
		}
	}
}

func (m *JobManager) summaryLocked(j *searchJob) JobSummary {
	s := JobSummary{
		ID:          j.id,
		Query:       j.query,
		Mode:        string(j.mode),
		Source:      j.source,
		Status:      j.status,
		WaitSec:     int(j.opts.Wait / time.Second),
		Limit:       j.opts.Limit,
		Count:       j.count,
		Phase:       j.phase,
		Strategy:    j.strategy,
		Failover:    j.failover,
		CreatedAt:   j.createdAt,
		StartedAt:   j.startedAt,
		FinishedAt:  j.finishedAt,
		ElapsedMs:   j.elapsedMs,
		Error:       j.errText,
		Truncated:   j.truncated,
		Diagnostics: j.diagnostics,
		Links: map[string]string{
			"self":    "/api/v1/search/jobs/" + j.id,
			"results": "/api/v1/search/jobs/" + j.id + "/results",
			"stream":  "/api/v1/search/jobs/" + j.id + "/stream",
			"cancel":  "/api/v1/search/jobs/" + j.id + "/cancel",
		},
	}
	return s
}

func (m *JobManager) pruneLocked(now time.Time) {
	kept := make([]string, 0, len(m.order))
	for _, id := range m.order {
		j := m.jobs[id]
		if j == nil {
			continue
		}
		if (j.status == JobDone || j.status == JobCanceled || j.status == JobFailed) &&
			j.finishedAt != nil && now.Sub(*j.finishedAt) > jobTTL {
			delete(m.jobs, id)
			continue
		}
		kept = append(kept, id)
	}
	m.order = kept
	if len(m.order) > jobMaxEntries {
		excess := len(m.order) - jobMaxEntries
		newOrder := make([]string, 0, jobMaxEntries)
		for _, id := range m.order {
			j := m.jobs[id]
			if excess > 0 && j != nil && (j.status == JobDone || j.status == JobCanceled || j.status == JobFailed) {
				delete(m.jobs, id)
				excess--
				continue
			}
			newOrder = append(newOrder, id)
		}
		m.order = newOrder
	}
}

func (m *JobManager) Wait(ctx context.Context, id string, cancelOnCancel bool) (SearchResponse, error) {
	if m == nil {
		return SearchResponse{}, ErrNotReady
	}
	m.mu.Lock()
	j := m.jobs[id]
	if j == nil {
		m.mu.Unlock()
		return SearchResponse{}, ErrJobNotFound
	}
	j.waiters++
	done := j.doneCh
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if jj := m.jobs[id]; jj != nil && jj.waiters > 0 {
			jj.waiters--
		}
		m.mu.Unlock()
	}()

	select {
	case <-done:
		m.mu.Lock()
		defer m.mu.Unlock()
		if j.err != nil {
			return SearchResponse{}, j.err
		}
		if j.response != nil {
			return *j.response, nil
		}
		return SearchResponse{
			Query:   j.query,
			State:   "STOPPED",
			Count:   len(j.results),
			Limit:   j.opts.Limit,
			Results: append([]Result(nil), j.results...),
			Mode:    string(j.mode),
		}, nil
	case <-ctx.Done():
		if cancelOnCancel {
			m.mu.Lock()
			if jj := m.jobs[id]; jj != nil && jj.waiters <= 1 && len(jj.subs) == 0 {
				m.cancelLocked(jj)
			}
			m.mu.Unlock()
		}
		return SearchResponse{}, ctx.Err()
	}
}

func (m *JobManager) Subscribe(id string) (*JobSubscription, error) {
	if m == nil {
		return nil, ErrNotReady
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return nil, ErrJobNotFound
	}
	sub := &JobSubscription{
		JobID:     j.id,
		Source:    j.source,
		Status:    j.status,
		Query:     j.query,
		Mode:      string(j.mode),
		WaitSec:   int(j.opts.Wait / time.Second),
		Limit:     j.opts.Limit,
		Count:     j.count,
		Phase:     j.phase,
		ElapsedMs: j.elapsedMs,
		Results:   append([]Result(nil), j.results...),
	}
	if j.status == JobDone || j.status == JobCanceled || j.status == JobFailed {
		sub.Finished = true
		sub.Response = j.response
		sub.Err = j.err
		return sub, nil
	}
	ch := make(chan JobEvent, 256)
	j.subs[ch] = struct{}{}
	sub.Events = ch
	sub.Unsubscribe = func() {
		m.mu.Lock()
		if jj := m.jobs[id]; jj != nil {
			delete(jj.subs, ch)
		}
		m.mu.Unlock()
	}
	return sub, nil
}

func trimJobResults(results []Result, already bool) ([]Result, bool) {
	if len(results) <= jobMaxStoredResults {
		return results, already
	}
	return results[:jobMaxStoredResults], true
}

// SortJobSummaries orders jobs newest first (helper for callers).
func SortJobSummaries(jobs []JobSummary) {
	sort.SliceStable(jobs, func(i, j int) bool {
		return jobs[i].CreatedAt.After(jobs[j].CreatedAt)
	})
}

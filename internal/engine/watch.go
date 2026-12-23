package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var ErrWatchNotFound = errors.New("watch not found")

const (
	defaultWatchInterval = 5 * time.Minute
	minWatchInterval     = 30 * time.Second
	maxWatchInterval     = 24 * time.Hour
	maxWatchResults      = 2000
	watchTickInterval    = 5 * time.Second
)

// Watch is one scheduled keyword search that accumulates deduplicated hits
// across runs.
type Watch struct {
	ID          string
	Query       string
	Mode        string
	IntervalSec int
	WaitSec     int
	Enabled     bool
	CreatedAt   time.Time
	LastRunAt   *time.Time
	LastError   string
	LastGained  int
	TotalRuns   int
	TotalFound  int
	Results     []Result
}

// WatchSummary is the API-safe view of a watch (no result payload).
type WatchSummary struct {
	ID          string     `json:"id"`
	Query       string     `json:"query"`
	Mode        string     `json:"mode"`
	IntervalSec int        `json:"interval_sec"`
	WaitSec     int        `json:"wait_sec,omitempty"`
	Enabled     bool       `json:"enabled"`
	CreatedAt   time.Time  `json:"created_at"`
	LastRunAt   *time.Time `json:"last_run_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	LastGained  int        `json:"last_gained"`
	TotalRuns   int        `json:"total_runs"`
	TotalFound  int        `json:"total_found"`
	NextRunAt   *time.Time `json:"next_run_at,omitempty"`
	ResultCount int        `json:"result_count"`
}

type watchPersist struct {
	Watches []watchPersistItem `json:"watches"`
}

type watchPersistItem struct {
	ID          string     `json:"id"`
	Query       string     `json:"query"`
	Mode        string     `json:"mode,omitempty"`
	IntervalSec int        `json:"interval_sec"`
	WaitSec     int        `json:"wait_sec,omitempty"`
	Enabled     bool       `json:"enabled"`
	CreatedAt   time.Time  `json:"created_at"`
	LastRunAt   *time.Time `json:"last_run_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	LastGained  int        `json:"last_gained"`
	TotalRuns   int        `json:"total_runs"`
	TotalFound  int        `json:"total_found"`
	Results     []Result   `json:"results,omitempty"`
}

// WatchManager runs watch searches in the background and persists their
// accumulated result pools next to config.yaml.
type WatchManager struct {
	engine *Engine
	log    *slog.Logger
	path   string

	ctx    context.Context
	cancel context.CancelFunc
	stopCh chan struct{}
	wg     sync.WaitGroup

	mu      sync.Mutex
	watches []*Watch
	seen    map[string]map[string]struct{}
	running map[string]bool
}

// WatchPathForConfig returns the watch store path beside config.yaml.
func WatchPathForConfig(configPath string) string {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" {
		return "watches.json"
	}
	return filepath.Join(filepath.Dir(configPath), "watches.json")
}

// StartWatchManager loads persisted watches and starts the scheduler loop.
func StartWatchManager(eng *Engine, path string, log *slog.Logger) *WatchManager {
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &WatchManager{
		engine:  eng,
		log:     log,
		path:    path,
		ctx:     ctx,
		cancel:  cancel,
		stopCh:  make(chan struct{}),
		seen:    make(map[string]map[string]struct{}),
		running: make(map[string]bool),
	}
	m.load()
	m.wg.Add(1)
	go m.loop()
	return m
}

// Close stops the scheduler and waits for an in-flight watch search to return.
func (m *WatchManager) Close() {
	if m == nil {
		return
	}
	select {
	case <-m.stopCh:
		return
	default:
		close(m.stopCh)
	}
	m.cancel()
	m.wg.Wait()
}

func (m *WatchManager) load() {
	data, err := os.ReadFile(m.path)
	if err != nil {
		if !os.IsNotExist(err) {
			m.log.Warn("watch store read failed", "path", m.path, "err", err)
		}
		return
	}
	var pf watchPersist
	if err := json.Unmarshal(data, &pf); err != nil {
		m.log.Warn("watch store parse failed", "path", m.path, "err", err)
		return
	}
	for _, item := range pf.Watches {
		w := &Watch{
			ID:          item.ID,
			Query:       item.Query,
			Mode:        item.Mode,
			IntervalSec: item.IntervalSec,
			WaitSec:     item.WaitSec,
			Enabled:     item.Enabled,
			CreatedAt:   item.CreatedAt,
			LastRunAt:   item.LastRunAt,
			LastError:   item.LastError,
			LastGained:  item.LastGained,
			TotalRuns:   item.TotalRuns,
			TotalFound:  item.TotalFound,
			Results:     item.Results,
		}
		if w.ID == "" || strings.TrimSpace(w.Query) == "" {
			continue
		}
		w.IntervalSec = clampWatchInterval(w.IntervalSec)
		if w.Mode == "" {
			w.Mode = string(ModeSmart)
		}
		w.TotalFound = len(w.Results)
		m.watches = append(m.watches, w)
		m.seen[w.ID] = buildWatchKeySet(w.Results)
	}
	m.log.Info("watch store loaded", "path", m.path, "watches", len(m.watches))
}

func (m *WatchManager) saveLocked() error {
	pf := watchPersist{Watches: make([]watchPersistItem, 0, len(m.watches))}
	for _, w := range m.watches {
		pf.Watches = append(pf.Watches, watchPersistItem{
			ID:          w.ID,
			Query:       w.Query,
			Mode:        w.Mode,
			IntervalSec: w.IntervalSec,
			WaitSec:     w.WaitSec,
			Enabled:     w.Enabled,
			CreatedAt:   w.CreatedAt,
			LastRunAt:   w.LastRunAt,
			LastError:   w.LastError,
			LastGained:  w.LastGained,
			TotalRuns:   w.TotalRuns,
			TotalFound:  w.TotalFound,
			Results:     w.Results,
		})
	}
	data, err := json.MarshalIndent(&pf, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(m.path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

func clampWatchInterval(sec int) int {
	if sec <= 0 {
		return int(defaultWatchInterval / time.Second)
	}
	minSec := int(minWatchInterval / time.Second)
	maxSec := int(maxWatchInterval / time.Second)
	if sec < minSec {
		return minSec
	}
	if sec > maxSec {
		return maxSec
	}
	return sec
}

func buildWatchKeySet(results []Result) map[string]struct{} {
	set := make(map[string]struct{}, len(results))
	for _, r := range results {
		set[watchResultKey(r)] = struct{}{}
	}
	return set
}

func watchResultKey(r Result) string {
	if strings.TrimSpace(r.Hash) != "" {
		return r.Hash
	}
	return r.FileName + "|" + fmt.Sprintf("%d", r.FileSize)
}

func (m *WatchManager) loop() {
	defer m.wg.Done()
	ticker := time.NewTicker(watchTickInterval)
	defer ticker.Stop()
	m.runDue()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.runDue()
		}
	}
}

func (m *WatchManager) runDue() {
	now := time.Now()
	m.mu.Lock()
	ids := make([]string, 0)
	for _, w := range m.watches {
		if !w.Enabled || m.running[w.ID] {
			continue
		}
		if w.LastRunAt != nil && now.Sub(*w.LastRunAt) < time.Duration(w.IntervalSec)*time.Second {
			continue
		}
		ids = append(ids, w.ID)
	}
	m.mu.Unlock()
	for _, id := range ids {
		if err := m.runWatch(id); err != nil {
			if errors.Is(err, ErrBusy) || errors.Is(err, context.Canceled) {
				return // foreground search is running or preempted us; retry next tick
			}
			m.log.Warn("watch run failed", "id", id, "err", err)
		}
	}
}

func (m *WatchManager) runWatch(id string) error {
	if m.engine == nil {
		return ErrNotReady
	}
	m.mu.Lock()
	if m.running[id] {
		m.mu.Unlock()
		return nil
	}
	var target *Watch
	for _, w := range m.watches {
		if w.ID == id {
			target = w
			break
		}
	}
	if target == nil {
		m.mu.Unlock()
		return ErrWatchNotFound
	}
	m.running[id] = true
	query := target.Query
	mode := ParseSearchMode(target.Mode)
	waitSec := target.WaitSec
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.running, id)
		m.mu.Unlock()
	}()

	opts := SearchOpts{
		Mode:       mode,
		Background: true,
	}
	if waitSec > 0 {
		opts.Wait = time.Duration(waitSec) * time.Second
	}
	resp, err := m.engine.Search(m.ctx, query, opts)
	if err != nil {
		if m.ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return err
		}
		if errors.Is(err, ErrBusy) {
			return err
		}
		m.mu.Lock()
		for _, w := range m.watches {
			if w.ID == id {
				now := time.Now()
				w.LastRunAt = &now
				w.LastError = err.Error()
				break
			}
		}
		_ = m.saveLocked()
		m.mu.Unlock()
		return err
	}

	added := 0
	m.mu.Lock()
	seen := m.seen[id]
	if seen == nil {
		seen = make(map[string]struct{})
		m.seen[id] = seen
	}
	for _, r := range resp.Results {
		key := watchResultKey(r)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		for _, w := range m.watches {
			if w.ID == id {
				w.Results = append(w.Results, r)
				added++
				break
			}
		}
	}
	now := time.Now()
	for _, w := range m.watches {
		if w.ID != id {
			continue
		}
		if len(w.Results) > maxWatchResults {
			w.Results = w.Results[len(w.Results)-maxWatchResults:]
		}
		w.LastRunAt = &now
		w.LastGained = added
		w.TotalRuns++
		w.TotalFound = len(w.Results)
		if resp.Error != "" {
			w.LastError = resp.Error
		} else {
			w.LastError = ""
		}
		break
	}
	saveErr := m.saveLocked()
	m.mu.Unlock()
	if saveErr != nil {
		m.log.Warn("watch store save failed", "path", m.path, "err", saveErr)
	}
	m.log.Info("watch run finished", "id", id, "query", query, "mode", string(mode), "gained", added)
	return nil
}

func (m *WatchManager) summaryLocked(w *Watch) WatchSummary {
	s := WatchSummary{
		ID:          w.ID,
		Query:       w.Query,
		Mode:        w.Mode,
		IntervalSec: w.IntervalSec,
		WaitSec:     w.WaitSec,
		Enabled:     w.Enabled,
		CreatedAt:   w.CreatedAt,
		LastRunAt:   w.LastRunAt,
		LastError:   w.LastError,
		LastGained:  w.LastGained,
		TotalRuns:   w.TotalRuns,
		TotalFound:  w.TotalFound,
		ResultCount: len(w.Results),
	}
	if w.Enabled {
		if w.LastRunAt == nil {
			next := time.Now()
			s.NextRunAt = &next
		} else {
			next := w.LastRunAt.Add(time.Duration(w.IntervalSec) * time.Second)
			s.NextRunAt = &next
		}
	}
	return s
}

// List returns all watches, newest first, without result payloads.
func (m *WatchManager) List() []WatchSummary {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]WatchSummary, 0, len(m.watches))
	for _, w := range m.watches {
		out = append(out, m.summaryLocked(w))
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// GetResults returns the accumulated results for one watch.
func (m *WatchManager) GetResults(id string) ([]Result, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range m.watches {
		if w.ID == id {
			return append([]Result(nil), w.Results...), true
		}
	}
	return nil, false
}

// Add creates a watch and starts its first background run immediately.
func (m *WatchManager) Add(query, mode string, intervalSec, waitSec int) (WatchSummary, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return WatchSummary{}, ErrEmptyQuery
	}
	if waitSec < 0 {
		waitSec = 0
	}
	if waitSec > 300 {
		waitSec = 300
	}
	parsedMode := ParseSearchMode(mode)
	w := &Watch{
		ID:          fmt.Sprintf("w%d", time.Now().UnixNano()),
		Query:       query,
		Mode:        string(parsedMode),
		IntervalSec: clampWatchInterval(intervalSec),
		WaitSec:     waitSec,
		Enabled:     true,
		CreatedAt:   time.Now(),
	}
	m.mu.Lock()
	m.watches = append(m.watches, w)
	m.seen[w.ID] = make(map[string]struct{})
	summary := m.summaryLocked(w)
	saveErr := m.saveLocked()
	m.mu.Unlock()
	if saveErr != nil {
		m.log.Warn("watch store save failed", "path", m.path, "err", saveErr)
	}
	go func(id string) {
		if err := m.runWatch(id); err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, context.Canceled) {
			m.log.Warn("watch initial run failed", "id", id, "err", err)
		}
	}(w.ID)
	return summary, nil
}

// Toggle flips or sets the enabled flag of a watch.
func (m *WatchManager) Toggle(id string, enabled *bool) (WatchSummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range m.watches {
		if w.ID != id {
			continue
		}
		if enabled != nil {
			w.Enabled = *enabled
		} else {
			w.Enabled = !w.Enabled
		}
		if err := m.saveLocked(); err != nil {
			m.log.Warn("watch store save failed", "path", m.path, "err", err)
		}
		return m.summaryLocked(w), nil
	}
	return WatchSummary{}, ErrWatchNotFound
}

// Delete removes a watch and its accumulated results.
func (m *WatchManager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, w := range m.watches {
		if w.ID != id {
			continue
		}
		m.watches = append(m.watches[:i], m.watches[i+1:]...)
		delete(m.seen, id)
		if err := m.saveLocked(); err != nil {
			m.log.Warn("watch store save failed", "path", m.path, "err", err)
		}
		return nil
	}
	return ErrWatchNotFound
}

// Trigger starts a run for one watch without waiting for it to finish.
func (m *WatchManager) Trigger(id string) error {
	if m == nil {
		return ErrWatchNotFound
	}
	m.mu.Lock()
	found := false
	for _, w := range m.watches {
		if w.ID == id {
			found = true
			break
		}
	}
	m.mu.Unlock()
	if !found {
		return ErrWatchNotFound
	}
	go func() {
		if err := m.runWatch(id); err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, context.Canceled) {
			m.log.Warn("watch trigger failed", "id", id, "err", err)
		}
	}()
	return nil
}

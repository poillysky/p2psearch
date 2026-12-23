package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	ed2k "github.com/goed2k/core"
	"github.com/goed2k/core/bootstrap"
	"github.com/p2psearch/p2psearch/internal/config"
	"github.com/p2psearch/p2psearch/internal/proxyutil"
)

var (
	ErrBusy            = errors.New("another search is in progress")
	ErrEmptyQuery      = errors.New("query is empty")
	ErrQueryTooLong    = errors.New("query is too long")
	ErrNotReady        = errors.New("ed2k engine is not ready")
	ErrModeUnavailable = errors.New("search mode unavailable")
)

// SearchMode selects which network paths a search uses.
type SearchMode string

const (
	ModeSmart  SearchMode = "smart"  // local + global + KAD, with enrich passes
	ModeLocal  SearchMode = "local"  // connected TCP servers only
	ModeGlobal SearchMode = "global" // UDP GlobSearch across server.met targets
	ModeKAD    SearchMode = "kad"    // KAD DHT only
)

// ParseSearchMode normalizes a mode parameter; empty/unknown falls back to smart.
func ParseSearchMode(s string) SearchMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "local", "server", "tcp":
		return ModeLocal
	case "global", "udp":
		return ModeGlobal
	case "kad", "dht":
		return ModeKAD
	default:
		return ModeSmart
	}
}

// Result is a search hit exposed to the HTTP/API layer.
type Result struct {
	FileName        string `json:"filename"`
	FileSize        int64  `json:"size"`
	Hash            string `json:"hash"`
	Sources         int    `json:"sources"`
	CompleteSources int    `json:"complete_sources"`
	Extension       string `json:"extension,omitempty"`
	FileType        string `json:"filetype,omitempty"`
	ED2K            string `json:"ed2k"`
	Source          string `json:"source"` // server / kad / both
}

// SearchDiagnostics records how a search was executed for observability.
type SearchDiagnostics struct {
	Mode             string         `json:"mode"`
	Scope            string         `json:"scope"`
	ConnectedServers int            `json:"connected_servers"`
	ServersQueried   int            `json:"servers_queried"`
	ServerHits       map[string]int `json:"server_hits,omitempty"`
	GlobalTargets    int            `json:"global_targets"`
	GlobalHits       int            `json:"global_hits"`
	EnrichPasses     int            `json:"enrich_passes"`
	Charsets         []string       `json:"charsets,omitempty"`
	ServerResults    int            `json:"server_results"`
	KadResults       int            `json:"kad_results"`
	BothResults      int            `json:"both_results"`
	KadNodes         int            `json:"kad_nodes"`
}

// LastSearch is the persisted-in-memory summary of the most recent search.
type LastSearch struct {
	Query       string             `json:"query"`
	Mode        string             `json:"mode"`
	State       string             `json:"state"`
	Count       int                `json:"count"`
	ElapsedMs   int64              `json:"elapsed_ms"`
	At          time.Time          `json:"at"`
	Error       string             `json:"error,omitempty"`
	Diagnostics *SearchDiagnostics `json:"diagnostics,omitempty"`
}

// Diagnostics is returned by /api/diagnostics.
type Diagnostics struct {
	Status     Status      `json:"status"`
	LastSearch *LastSearch `json:"last_search,omitempty"`
}

// SearchResponse is returned by Search.
type SearchResponse struct {
	Query       string             `json:"query"`
	State       string             `json:"state"`
	Count       int                `json:"count"`
	Limit       int                `json:"limit"`
	ElapsedMs   int64              `json:"elapsed_ms"`
	Error       string             `json:"error,omitempty"`
	Results     []Result           `json:"results"`
	Strategy    string             `json:"strategy,omitempty"` // local+global+kad | failover+backup
	Failover    bool               `json:"failover,omitempty"`
	Mode        string             `json:"mode,omitempty"`
	Diagnostics *SearchDiagnostics `json:"diagnostics,omitempty"`
}

// ServerInfo exposes per-server connection and ID details for diagnostics.
type ServerInfo struct {
	Address       string `json:"address"`
	Name          string `json:"name,omitempty"`
	IDClass       string `json:"id_class"`
	ClientID      int32  `json:"client_id,omitempty"`
	Users         int32  `json:"users,omitempty"`
	Files         int32  `json:"files,omitempty"`
	UDPStatsValid bool   `json:"udp_stats_valid,omitempty"`
	UDPUsers      uint32 `json:"udp_users,omitempty"`
	UDPFiles      uint32 `json:"udp_files,omitempty"`
	Primary       bool   `json:"primary,omitempty"`
	Obfuscated    bool   `json:"obfuscated,omitempty"`
}

// Status is a lightweight health snapshot.
type Status struct {
	Ready            bool         `json:"ready"`
	Servers          string       `json:"servers,omitempty"`
	ConnectedServers []string     `json:"connected_servers,omitempty"`
	ConnectedCount   int          `json:"connected_count"`
	ConfiguredCount  int          `json:"configured_count"`
	DHTEnabled       bool         `json:"dht_enabled"`
	DHTNodes         int          `json:"dht_nodes,omitempty"`
	Searching        bool         `json:"searching"`
	Proxy            string       `json:"proxy,omitempty"`
	SearchViaProxy   bool         `json:"search_via_proxy"`
	TCPPort          int          `json:"tcp_port,omitempty"`
	UDPPort          int          `json:"udp_port,omitempty"`
	ClientID         int32        `json:"client_id,omitempty"`
	IDClass          string       `json:"id_class,omitempty"`
	HighID           bool         `json:"high_id"`
	ServersDetail    []ServerInfo `json:"servers_detail,omitempty"`
}

// SearchOpts controls a single search call.
type SearchOpts struct {
	Wait               time.Duration
	Limit              int
	Mode               SearchMode
	MinSize            int64
	MaxSize            int64
	MinSources         int
	MinCompleteSources int
	FileType           string
	Extension          string
	// Strict keeps only hits whose filename contains every query token
	// (falls back to all hits when nothing matches).
	Strict bool
	// Background marks scheduled/watch searches so a foreground search can
	// preempt them instead of failing with ErrBusy.
	Background bool
}

// Engine wraps goed2k for search-only use.
type Engine struct {
	client *ed2k.Client
	app    *config.App
	log    *slog.Logger

	mu               sync.Mutex
	searching        bool
	searchBackground bool
	cancelSearch     context.CancelFunc
	stopCh           chan struct{}
	wg               sync.WaitGroup

	// discovered holds server.met addresses ranked by file count, refreshed at
	// bootstrap. Keeping it here means a search never touches the network just
	// to widen its server pool.
	discMu          sync.RWMutex
	discovered      []string
	discFetchMu     sync.Mutex
	discRefreshMu   sync.Mutex
	lastDiscRefresh time.Time

	// health tracks handshake success/timeout per server. High-Files servers are
	// demoted on failure, never deleted from config (see server_health.go).
	health *serverHealthMap

	lastMu     sync.RWMutex
	lastSearch *LastSearch
}

// Start boots the ed2k client and begins server/KAD bootstrap.
func Start(app *config.App, log *slog.Logger) (*Engine, error) {
	if log == nil {
		log = slog.Default()
	}
	if app == nil {
		def := config.Default()
		app = &def
	}
	bcfg := app.BootstrapConfig()
	client, err := bootstrap.InitClient(bcfg, log)
	if err != nil {
		return nil, err
	}
	// KAD only via shared bootstrap helper; servers are connected by us.
	bootstrap.RunBackground(client, bcfg, func(format string, args ...any) {
		log.Warn(fmt.Sprintf(format, args...))
	})

	e := &Engine{
		client: client,
		app:    app,
		log:    log,
		stopCh: make(chan struct{}),
		health: newServerHealthMap(),
	}
	e.wg.Add(1)
	go e.refreshLoop()
	go e.bootstrapServers(false)
	return e, nil
}

// Close stops the refresh loop and underlying client.
func (e *Engine) Close() {
	if e == nil {
		return
	}
	select {
	case <-e.stopCh:
	default:
		close(e.stopCh)
	}
	e.wg.Wait()
	if e.client != nil {
		e.client.Close()
	}
}

// Status returns readiness info for /api/status.
func (e *Engine) Status() Status {
	if e == nil || e.client == nil {
		return Status{Ready: false}
	}
	e.mu.Lock()
	searching := e.searching
	e.mu.Unlock()

	snaps := e.client.ServerStatuses()
	connected := e.connectedServerAddrs()
	st := Status{
		Ready:            true,
		Servers:          strings.Join(connected, ","),
		ConnectedServers: connected,
		ConnectedCount:   len(connected),
		ConfiguredCount:  len(snaps),
		DHTEnabled:       e.app.EnableKAD,
		Searching:        searching,
		Proxy:            proxyutil.RedactString(e.app.ProxyURL),
		SearchViaProxy:   proxyutil.SearchTunneled(),
		TCPPort:          e.app.ListenPort,
		UDPPort:          e.app.UDPPort,
		IDClass:          "UNKNOWN",
	}
	details := make([]ServerInfo, 0, len(snaps))
	for _, s := range snaps {
		if !s.HandshakeCompleted && !s.Connected {
			continue
		}
		addr := s.Address
		if addr == "" {
			addr = s.Identifier
		}
		info := ServerInfo{
			Address:       addr,
			Name:          s.Name,
			IDClass:       s.IDClass(),
			ClientID:      s.ClientID,
			Users:         s.StatusUsers,
			Files:         s.StatusFiles,
			UDPStatsValid: s.UDPStatsValid,
			UDPUsers:      s.UDPUsers,
			UDPFiles:      s.UDPFiles,
			Primary:       s.Primary,
			Obfuscated:    s.ObfuscationTCPPort > 0,
		}
		details = append(details, info)
		if s.HandshakeCompleted && s.ClientID != 0 && st.ClientID == 0 {
			st.ClientID = s.ClientID
			st.IDClass = s.IDClass()
			st.HighID = !ed2k.IsLowID(s.ClientID)
		}
	}
	sort.SliceStable(details, func(i, j int) bool {
		if details[i].Address != details[j].Address {
			return details[i].Address < details[j].Address
		}
		return details[i].Name < details[j].Name
	})
	st.ServersDetail = details
	if e.app.EnableKAD {
		st.DHTNodes = e.client.DHTStatus().KnownNodes
	}
	return st
}

// Diagnostics returns the current status plus the most recent search report.
func (e *Engine) Diagnostics() Diagnostics {
	if e == nil {
		return Diagnostics{}
	}
	out := Diagnostics{Status: e.Status()}
	e.lastMu.RLock()
	if e.lastSearch != nil {
		cp := *e.lastSearch
		if e.lastSearch.Diagnostics != nil {
			d := *e.lastSearch.Diagnostics
			if d.ServerHits != nil {
				d.ServerHits = copyHitCounts(d.ServerHits)
			}
			if d.Charsets != nil {
				d.Charsets = append([]string(nil), d.Charsets...)
			}
			cp.Diagnostics = &d
		}
		out.LastSearch = &cp
	}
	e.lastMu.RUnlock()
	return out
}

func (e *Engine) setLastSearch(ls *LastSearch) {
	e.lastMu.Lock()
	e.lastSearch = ls
	e.lastMu.Unlock()
}

func copyHitCounts(in map[string]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (e *Engine) connectedServerAddrs() []string {
	snaps := e.client.ServerStatuses()
	out := make([]string, 0, len(snaps))
	for _, s := range snaps {
		if !s.HandshakeCompleted {
			continue
		}
		addr := s.Address
		if addr == "" {
			addr = s.Identifier
		}
		out = append(out, addr)
	}
	return out
}

// SearchProgress is a partial snapshot pushed to a streaming client while a
// search is still running. Delta carries only results the client has not seen
// yet; Count is the running total of unique results found so far.
type SearchProgress struct {
	Query     string   `json:"query"`
	Phase     string   `json:"phase"`
	State     string   `json:"state"`
	Delta     []Result `json:"delta,omitempty"`
	Count     int      `json:"count"`
	Limit     int      `json:"limit"`
	ElapsedMs int64    `json:"elapsed_ms"`
	Strategy  string   `json:"strategy,omitempty"`
	Failover  bool     `json:"failover,omitempty"`
}

const (
	// streamEmitInterval coalesces result frames: new hits are pushed at most
	// this often, so a fast stream does not become a flood of tiny SSE frames.
	streamEmitInterval = 200 * time.Millisecond
	// streamHeartbeatInterval keeps a frame flowing even when no new result
	// arrived, so the client's elapsed timer never looks frozen.
	streamHeartbeatInterval = 700 * time.Millisecond
)

// Search runs one ed2k/KAD search and waits until finished or timeout.
// Strategy: concurrent search on priority servers, KAD as supplement;
// stream partial hits immediately; keep searching for the full wait budget
// (with backup enrich passes) so late unique results still arrive.
func (e *Engine) Search(ctx context.Context, query string, opts SearchOpts) (SearchResponse, error) {
	return e.search(ctx, query, opts, nil)
}

// SearchStream is Search with incremental progress. emit is invoked on the
// search goroutine for every frame; returning an error from it aborts the
// search early, which is how an SSE client hanging up tears the search down.
func (e *Engine) SearchStream(ctx context.Context, query string, opts SearchOpts, emit func(SearchProgress) error) (SearchResponse, error) {
	return e.search(ctx, query, opts, emit)
}

func (e *Engine) search(ctx context.Context, query string, opts SearchOpts, emit func(SearchProgress) error) (SearchResponse, error) {
	query = NormalizeQuery(query)
	if query == "" {
		return SearchResponse{}, ErrEmptyQuery
	}
	if utf8.RuneCountInString(query) > maxQueryRunes {
		return SearchResponse{}, ErrQueryTooLong
	}
	if e == nil || e.client == nil {
		return SearchResponse{}, ErrNotReady
	}

	wait := opts.Wait
	if wait <= 0 {
		wait = e.app.DefaultWait
	}
	if wait > 5*time.Minute {
		wait = 5 * time.Minute
	}
	limit := e.app.ClampLimit(opts.Limit)

	mode := ParseSearchMode(string(opts.Mode))
	scope := scopeForMode(mode, e.app.EnableKAD)
	if scope == 0 {
		return SearchResponse{}, fmt.Errorf("%w: KAD 未启用", ErrModeUnavailable)
	}

	runCtx, err := e.acquireSearch(ctx, opts.Background)
	if err != nil {
		return SearchResponse{}, err
	}
	ctx = runCtx
	defer e.releaseSearch()

	_ = e.client.StopSearch()
	started := time.Now()
	if wait >= 30*time.Second {
		e.maybeRefreshDiscovered(10 * time.Minute)
	}

	emitter := newProgressEmitter(emit, query, limit, started)
	if mode != ModeSmart {
		emitter.setStrategy(scopeLabel(scope))
	}
	onSnap := func(cur ed2k.SearchSnapshot) { emitter.push(cur, time.Now()) }

	priority := e.app.PrioritySlice()
	warmDeadline := time.Now().Add(searchWarmupBudget(wait))
	if mode == ModeSmart || mode == ModeLocal {
		e.ensureConnected(ctx, priority, "priority", warmDeadline)
		// Widen the server pool up-front so the first search already reaches backups.
		if mode == ModeSmart {
			if backups := e.pickBackupServers(); len(backups) > 0 {
				e.connectManyCtx(ctx, backups, warmDeadline)
			}
		}
	}

	var snap ed2k.SearchSnapshot

	totalConnected := len(e.connectedServerAddrs())
	if totalConnected == 0 && (mode == ModeSmart || mode == ModeLocal) {
		e.log.Info("no servers online after widen", "priority", len(priority))
		emitter.markNoServers()
	}

	globalTargets := []string{}
	if mode == ModeSmart || mode == ModeGlobal {
		globalTargets = e.globalSearchTargets(28, 0)
	}
	if mode == ModeGlobal && len(globalTargets) == 0 {
		return SearchResponse{}, fmt.Errorf("%w: 没有可用的 Global UDP 服务器目标", ErrModeUnavailable)
	}

	baseParams := ed2k.SearchParams{
		Query:              query,
		Scope:              scope,
		Charset:            "utf8", // public servers mostly match UTF-8; GBK is a CJK enrich pass
		MinSize:            opts.MinSize,
		MaxSize:            opts.MaxSize,
		MinSources:         opts.MinSources,
		MinCompleteSources: opts.MinCompleteSources,
		FileType:           strings.TrimSpace(opts.FileType),
		Extension:          strings.TrimSpace(opts.Extension),
		GlobalServers:      globalTargets,
		GlobalMax:          28,
	}
	handle, err := e.client.StartSearch(baseParams)
	if err != nil {
		return SearchResponse{}, err
	}
	e.log.Info("search started",
		"query", query,
		"mode", string(mode),
		"scope", scopeLabel(scope),
		"tcp_servers", totalConnected,
		"global_udp", len(globalTargets),
		"kad", scope&ed2k.SearchScopeDHT != 0,
	)

	// Remember every server we already queried so enrich rotates to fresh
	// indexes instead of reconnecting the same peers we just dropped.
	triedServers := make(map[string]struct{}, 64)
	markTried := func(addrs ...string) {
		for _, a := range addrs {
			a = strings.TrimSpace(a)
			if a != "" {
				triedServers[a] = struct{}{}
			}
		}
	}
	markTried(e.connectedServerAddrs()...)
	markTried(globalTargets...)

	// First pass: stream hits live; plateau early so enrich gets wall-clock.
	canceled := false
	snap = e.waitSearch(ctx, handle, wait, limit, onSnap, true)
	if emitter.failed() {
		_ = handle.Stop()
		return SearchResponse{}, emitter.errValue()
	}
	if ctx.Err() != nil {
		_ = handle.Stop()
		if opts.Background {
			return SearchResponse{}, ctx.Err()
		}
		snap = handle.Snapshot()
		snap.State = ed2k.SearchStateStopped
		canceled = true
	}

	// Charset rotation: UTF-8 first (above). For CJK, also try GBK once — some
	// Chinese-indexed shares only answer GBK. Never lead with GBK: it collapses
	// hit counts on typical EU/US servers.
	charsets := []string{}
	if containsCJK(query) {
		charsets = []string{"gbk"}
	}

	// Keep searching while wait remains. Servers often finish their first batch
	// early; reconnecting backups and re-querying fills in late/unique hits.
	// Fixed modes (local/global/kad) stay single-pass: the user asked for that
	// network only, and enrich would widen it behind their back.
	maxEnrichPasses := 3
	if mode != ModeSmart {
		maxEnrichPasses = 0
	} else if wait >= 45*time.Second {
		maxEnrichPasses = 5
	}
	enrichPasses := 0
	charsetsUsed := []string{"utf8"}
	charsetIdx := 0
	for pass := 0; pass < maxEnrichPasses && !canceled; pass++ {
		remain := wait - time.Since(started)
		if remain < 4*time.Second {
			break
		}
		if limit > 0 && len(snap.Results) >= limit {
			break
		}
		if snap.State == ed2k.SearchStateFailed && len(snap.Results) == 0 && pass == 0 {
			break
		}

		// Charset changes (GBK) keep/widen the TCP pool — indexes differ by
		// encoding, so peers already hit with UTF-8 are still useful. Same-
		// charset passes rotate away used non-priority peers and only dial
		// addresses never tried on this query.
		enrichGlobalMax := 32
		rotateWant := 6
		if len(snap.Results) < 20 {
			enrichGlobalMax = 48
			rotateWant = 10
		}
		if len(snap.Results) < 5 {
			enrichGlobalMax = 60
			rotateWant = 12
		}
		var fresh []string
		changingCharset := charsetIdx < len(charsets)
		if changingCharset {
			fresh = e.pickBackupServers()
		} else {
			_ = e.rotateNonPriorityServers(rotateWant)
			fresh = e.pickServersExcluding(triedServers, rotateWant)
		}
		gotNewTCP := false
		if len(fresh) > 0 {
			e.log.Info("search enrich pass",
				"query", query,
				"pass", pass+1,
				"have", len(snap.Results),
				"connected", len(e.connectedServerAddrs()),
				"fresh", len(fresh),
				"charset_rotate", changingCharset,
				"remain_ms", remain.Milliseconds(),
			)
			enrichDeadline := time.Now().Add(enrichWarmupBudget(remain))
			beforeTCP := e.connectedSet()
			e.connectManyCtx(ctx, fresh, enrichDeadline)
			markTried(fresh...)
			for _, a := range e.connectedServerAddrs() {
				if _, was := beforeTCP[a]; !was {
					gotNewTCP = true
				}
			}
		} else if pass > 0 && charsetIdx >= len(charsets) {
			e.log.Info("search enrich skip", "pass", pass+1, "reason", "no fresh servers or charset left")
			break
		}

		charset := "utf8"
		doingCharset := false
		if charsetIdx < len(charsets) {
			charset = charsets[charsetIdx]
			charsetIdx++
			doingCharset = true
		}
		// Pass 0 always runs at least one enrich (Global offset and/or GBK)
		// even when every known TCP peer was already tried — otherwise English
		// queries never enter enrich and "补搜" is a no-op.
		if !doingCharset && !gotNewTCP && len(fresh) == 0 && pass > 0 {
			e.log.Info("search enrich skip", "pass", pass+1, "reason", "nothing left to try")
			break
		}

		prev := snap
		_ = handle.Stop()
		time.Sleep(60 * time.Millisecond)

		emitter.enterEnrich()

		var globTargets []string
		if charset != "utf8" {
			// Charset pass: re-probe a broad Global set (encoding changes hits).
			globTargets = e.globalSearchTargets(enrichGlobalMax, 0)
		} else {
			globTargets = e.globalSearchTargets(enrichGlobalMax, (pass+1)*20)
			filtered := filterAddrs(globTargets, triedServers)
			if len(filtered) >= 8 {
				globTargets = filtered
			}
		}
		markTried(globTargets...)

		enrichPasses++
		charsetsUsed = append(charsetsUsed, charset)
		enrichParams := baseParams
		enrichParams.Charset = charset
		enrichParams.GlobalServers = globTargets
		enrichParams.GlobalMax = enrichGlobalMax
		handle, err = e.client.StartSearch(enrichParams)
		if err != nil {
			return SearchResponse{}, err
		}
		e.log.Info("search enrich querying",
			"pass", pass+1,
			"charset", charset,
			"tcp", len(e.connectedServerAddrs()),
			"global_udp", len(globTargets),
			"new_tcp", gotNewTCP,
		)
		remain = wait - time.Since(started)
		if remain < 4*time.Second {
			remain = 4 * time.Second
		}
		before := len(prev.Results)
		// Enrich must spend its budget: early plateau would kill GBK/Global
		// before unique hits arrive (seen as "补搜无新增").
		snap = e.waitSearch(ctx, handle, remain, limit, onSnap, false)
		if emitter.failed() {
			_ = handle.Stop()
			return SearchResponse{}, emitter.errValue()
		}
		if ctx.Err() != nil {
			_ = handle.Stop()
			if opts.Background {
				return SearchResponse{}, ctx.Err()
			}
			partial := handle.Snapshot()
			partial.State = ed2k.SearchStateStopped
			snap = mergeSearchSnapshots(prev, partial)
			canceled = true
			break
		}
		snap = mergeSearchSnapshots(prev, snap)
		gained := len(snap.Results) - before
		e.log.Info("search enrich merged",
			"pass", pass+1,
			"have", len(snap.Results),
			"gained", gained,
			"charset", charset,
		)
		if gained <= 0 && charsetIdx >= len(charsets) && !gotNewTCP {
			e.log.Info("search enrich plateau", "have", len(snap.Results), "pass", pass+1)
			break
		}
	}

	results := make([]Result, 0, len(snap.Results))
	for _, r := range snap.Results {
		results = append(results, toResult(r))
	}
	if opts.Strict {
		results = filterStrict(query, results)
	}
	results = rankResults(query, results)
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}

	strategy, failover := emitter.strategyLabel()
	diag := buildSearchDiagnostics(mode, scope, snap, totalConnected, len(globalTargets), enrichPasses, charsetsUsed, e.kadNodeCount())
	elapsed := time.Since(started).Milliseconds()
	resp := SearchResponse{
		Query:       query,
		State:       string(snap.State),
		Count:       len(results),
		Limit:       limit,
		ElapsedMs:   elapsed,
		Error:       snap.Error,
		Results:     results,
		Strategy:    strategy,
		Failover:    failover,
		Mode:        string(mode),
		Diagnostics: diag,
	}
	e.setLastSearch(&LastSearch{
		Query:       query,
		Mode:        string(mode),
		State:       resp.State,
		Count:       resp.Count,
		ElapsedMs:   elapsed,
		At:          time.Now(),
		Error:       resp.Error,
		Diagnostics: diag,
	})
	e.log.Info("search finished",
		"query", query,
		"mode", string(mode),
		"count", resp.Count,
		"limit", limit,
		"state", resp.State,
		"strategy", strategy,
		"failover", failover,
		"elapsed_ms", resp.ElapsedMs,
		"enrich_passes", enrichPasses,
		"servers", totalConnected,
	)
	return resp, nil
}

// acquireSearch takes the single-search lock. A foreground search preempts a
// running background (watch) search; if another foreground search is just
// unwinding (for example the browser aborted the previous SSE request) it
// waits briefly instead of failing immediately with ErrBusy.
func (e *Engine) acquireSearch(parent context.Context, background bool) (context.Context, error) {
	deadline := time.Now().Add(6 * time.Second)
	for {
		if err := parent.Err(); err != nil {
			return nil, err
		}
		e.mu.Lock()
		if !e.searching {
			e.searching = true
			e.searchBackground = background
			runCtx, cancel := context.WithCancel(parent)
			e.cancelSearch = cancel
			e.mu.Unlock()
			return runCtx, nil
		}
		if background {
			e.mu.Unlock()
			return nil, ErrBusy
		}
		cancel := e.cancelSearch
		wasBackground := e.searchBackground
		e.mu.Unlock()
		if wasBackground && cancel != nil {
			cancel()
		}
		for {
			if err := parent.Err(); err != nil {
				return nil, err
			}
			time.Sleep(40 * time.Millisecond)
			e.mu.Lock()
			if !e.searching {
				e.mu.Unlock()
				break
			}
			if time.Now().After(deadline) {
				e.mu.Unlock()
				return nil, ErrBusy
			}
			e.mu.Unlock()
		}
	}
}

// CancelSearch stops the currently running foreground search. The search
// returns whatever partial results it has with state STOPPED.
func (e *Engine) CancelSearch() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.searching || e.searchBackground || e.cancelSearch == nil {
		return false
	}
	e.cancelSearch()
	return true
}

func (e *Engine) releaseSearch() {
	e.mu.Lock()
	if e.cancelSearch != nil {
		e.cancelSearch()
		e.cancelSearch = nil
	}
	e.searching = false
	e.searchBackground = false
	e.mu.Unlock()
}

func scopeForMode(mode SearchMode, kadEnabled bool) ed2k.SearchScope {
	switch mode {
	case ModeLocal:
		return ed2k.SearchScopeServer
	case ModeGlobal:
		return ed2k.SearchScopeGlobal
	case ModeKAD:
		if kadEnabled {
			return ed2k.SearchScopeDHT
		}
		return 0
	default:
		scope := ed2k.SearchScopeServer | ed2k.SearchScopeGlobal
		if kadEnabled {
			scope |= ed2k.SearchScopeDHT
		}
		return scope
	}
}

func scopeLabel(scope ed2k.SearchScope) string {
	parts := make([]string, 0, 3)
	if scope&ed2k.SearchScopeServer != 0 {
		parts = append(parts, "server")
	}
	if scope&ed2k.SearchScopeGlobal != 0 {
		parts = append(parts, "global")
	}
	if scope&ed2k.SearchScopeDHT != 0 {
		parts = append(parts, "kad")
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, "+")
}

func (e *Engine) kadNodeCount() int {
	if e == nil || e.client == nil || !e.app.EnableKAD {
		return 0
	}
	return e.client.DHTStatus().KnownNodes
}

func buildSearchDiagnostics(mode SearchMode, scope ed2k.SearchScope, snap ed2k.SearchSnapshot, connected, globalTargets, enrichPasses int, charsets []string, kadNodes int) *SearchDiagnostics {
	diag := &SearchDiagnostics{
		Mode:             string(mode),
		Scope:            scopeLabel(scope),
		ConnectedServers: connected,
		ServersQueried:   len(snap.ServerHits),
		ServerHits:       copyHitCounts(snap.ServerHits),
		GlobalTargets:    globalTargets,
		GlobalHits:       snap.GlobalHits,
		EnrichPasses:     enrichPasses,
		Charsets:         append([]string(nil), charsets...),
		KadNodes:         kadNodes,
	}
	for _, r := range snap.Results {
		server := r.Source&ed2k.SearchResultServer != 0
		kad := r.Source&ed2k.SearchResultKAD != 0
		switch {
		case server && kad:
			diag.BothResults++
		case kad:
			diag.KadResults++
		default:
			diag.ServerResults++
		}
	}
	return diag
}

// waitSearch polls the search handle until the natural end or the wait budget.
//
// When allowPlateau is true (first pass), once TCP is done and the unique-hit
// count has been flat for a couple of seconds, it returns early so enrich can
// spend the remaining wait on fresh servers / GBK. Enrich passes must pass
// allowPlateau=false — otherwise Global/GBK get killed mid-collect and the UI
// shows "补搜无新增".
func (e *Engine) waitSearch(ctx context.Context, handle ed2k.SearchHandle, budget time.Duration, limit int, onSnap func(ed2k.SearchSnapshot), allowPlateau bool) ed2k.SearchSnapshot {
	deadline := time.Now().Add(budget)
	started := time.Now()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	report := func(s ed2k.SearchSnapshot) {
		if onSnap != nil {
			onSnap(s)
		}
	}

	var snap ed2k.SearchSnapshot
	lastCount := -1
	var lastGrowth time.Time
	tcpDoneSeen := false
	var tcpDoneAt time.Time

	for {
		snap = handle.Snapshot()
		report(snap)
		n := len(snap.Results)

		if n != lastCount {
			if n > lastCount {
				lastGrowth = time.Now()
			}
			lastCount = n
		}

		if snap.State == ed2k.SearchStateFinished ||
			snap.State == ed2k.SearchStateStopped ||
			snap.State == ed2k.SearchStateFailed {
			break
		}
		if limit > 0 && n >= limit {
			_ = handle.Stop()
			latest := handle.Snapshot()
			if len(latest.Results) >= len(snap.Results) {
				snap = latest
			}
			snap = finishSnapshotState(snap)
			report(snap)
			break
		}

		if !snap.ServerBusy {
			if !tcpDoneSeen {
				tcpDoneSeen = true
				tcpDoneAt = time.Now()
			}
		} else {
			tcpDoneSeen = false
		}

		select {
		case <-ctx.Done():
			_ = handle.Stop()
			final := handle.Snapshot()
			report(final)
			return final
		case <-ticker.C:
			now := time.Now()
			if now.After(deadline) {
				_ = handle.Stop()
				time.Sleep(120 * time.Millisecond)
				latest := handle.Snapshot()
				if len(latest.Results) >= len(snap.Results) {
					snap = latest
				}
				snap = finishSnapshotState(snap)
				report(snap)
				return snap
			}
			if allowPlateau && tcpDoneSeen && n > 0 &&
				!lastGrowth.IsZero() && now.Sub(lastGrowth) >= 2500*time.Millisecond &&
				(snap.GlobalBusy || snap.DHTBusy) {
				// Sparse queries (typical CJK on EU indexes) gain more from
				// letting Global/KAD finish than from an empty enrich loop.
				minElapsed := 4 * time.Second
				if n < 100 {
					minElapsed = 10 * time.Second
				}
				if now.Sub(started) >= minElapsed && now.Sub(tcpDoneAt) >= 1500*time.Millisecond {
					e.log.Info("search plateau after TCP — handing rest to enrich",
						"have", n,
						"elapsed_ms", now.Sub(started).Milliseconds(),
						"global", snap.GlobalBusy,
						"kad", snap.DHTBusy,
					)
					_ = handle.Stop()
					time.Sleep(80 * time.Millisecond)
					latest := handle.Snapshot()
					if len(latest.Results) >= len(snap.Results) {
						snap = latest
					}
					snap = finishSnapshotState(snap)
					report(snap)
					return snap
				}
			}
		}
	}
	return snap
}

// finishSnapshotState marks a snapshot that ended because the wait budget,
// result limit or plateau was reached as finished; only an explicit cancel
// leaves the state as STOPPED.
func finishSnapshotState(snap ed2k.SearchSnapshot) ed2k.SearchSnapshot {
	if snap.State == ed2k.SearchStateRunning || snap.State == ed2k.SearchStateStopped {
		snap.State = ed2k.SearchStateFinished
	}
	return snap
}

// waitForAnyServer was removed: the warm-up windows inside connectMany already
// give a cold pool its grace period, and waiting again afterwards only added
// fixed latency when the pool was unreachable.

// mergeSearchSnapshots unions two result sets by file hash, keeping the richer sources count.
func mergeSearchSnapshots(a, b ed2k.SearchSnapshot) ed2k.SearchSnapshot {
	out := b
	if len(a.Results) == 0 {
		out.ServerHits = mergeHitMaps(a.ServerHits, b.ServerHits)
		out.GlobalHits = a.GlobalHits + b.GlobalHits
		return out
	}
	if len(b.Results) == 0 {
		out = a
		out.ServerHits = mergeHitMaps(a.ServerHits, b.ServerHits)
		out.GlobalHits = a.GlobalHits + b.GlobalHits
		return out
	}
	out.ServerHits = mergeHitMaps(a.ServerHits, b.ServerHits)
	out.GlobalHits = a.GlobalHits + b.GlobalHits
	byHash := make(map[string]ed2k.SearchResult, len(a.Results)+len(b.Results))
	order := make([]string, 0, len(a.Results)+len(b.Results))
	add := func(r ed2k.SearchResult) {
		key := resultKey(r)
		if prev, ok := byHash[key]; ok {
			prev.FileName = betterResultFileName(prev.FileName, r.FileName)
			if prev.FileSize == 0 && r.FileSize > 0 {
				prev.FileSize = r.FileSize
			}
			if r.Sources > prev.Sources {
				prev.Sources = r.Sources
			}
			if r.CompleteSources > prev.CompleteSources {
				prev.CompleteSources = r.CompleteSources
			}
			if prev.Extension == "" {
				prev.Extension = r.Extension
			}
			if prev.FileType == "" {
				prev.FileType = r.FileType
			}
			prev.Source |= r.Source
			byHash[key] = prev
			return
		}
		byHash[key] = r
		order = append(order, key)
	}
	for _, r := range a.Results {
		add(r)
	}
	for _, r := range b.Results {
		add(r)
	}
	merged := make([]ed2k.SearchResult, 0, len(order))
	for _, key := range order {
		merged = append(merged, byHash[key])
	}
	out.Results = merged
	if a.Error != "" && out.Error == "" {
		out.Error = a.Error
	}
	return out
}

func mergeHitMaps(a, b map[string]int) map[string]int {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	out := make(map[string]int, len(a)+len(b))
	for k, v := range a {
		out[k] += v
	}
	for k, v := range b {
		out[k] += v
	}
	return out
}

func (e *Engine) shouldFailover(snap ed2k.SearchSnapshot, priority []string) bool {
	if snap.State == ed2k.SearchStateFailed {
		return true
	}
	if e.countConnected(priority) == 0 {
		return true
	}
	if len(snap.Results) == 0 {
		return true
	}
	return false
}

func (e *Engine) countConnected(addrs []string) int {
	connected := e.connectedSet()
	n := 0
	for _, a := range addrs {
		if _, ok := connected[strings.TrimSpace(a)]; ok {
			n++
		}
	}
	return n
}

func (e *Engine) connectedSet() map[string]struct{} {
	set := make(map[string]struct{})
	for _, a := range e.connectedServerAddrs() {
		set[a] = struct{}{}
	}
	return set
}

func (e *Engine) ensureConnected(ctx context.Context, addrs []string, label string, deadline time.Time) {
	connected := e.connectedSet()
	missing := make([]string, 0, len(addrs))
	for _, a := range addrs {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if _, ok := connected[a]; !ok {
			missing = append(missing, a)
		}
	}
	if len(missing) == 0 {
		return
	}
	e.log.Info("ensuring servers connected", "role", label, "missing", len(missing))
	e.connectManyCtx(ctx, missing, deadline)
}

// pickBackupServers returns unused backup addresses up to the MaxTotalServers
// cap, preferring server.met entries ranked by file count (bigger indexes) and
// falling back to the static all_servers list. Handshake-timeout servers are
// tried only after healthier ones (never removed from the met ranking).
func (e *Engine) pickBackupServers() []string {
	return e.pickServersExcluding(nil, e.app.MaxTotalServers)
}

// pickServersExcluding returns up to `need` backup addresses that are not
// currently connected, not in the priority list, and not in exclude (servers
// already queried during this search).
func (e *Engine) pickServersExcluding(exclude map[string]struct{}, need int) []string {
	if need <= 0 {
		return nil
	}
	connected := e.connectedSet()
	slots := e.app.MaxTotalServers - len(connected)
	if slots <= 0 {
		return nil
	}
	if need > slots {
		need = slots
	}

	priority := make(map[string]struct{})
	for _, a := range e.app.PrioritySlice() {
		priority[strings.TrimSpace(a)] = struct{}{}
	}

	seen := make(map[string]struct{}, len(connected)+len(e.app.AllServers)+32)
	for a := range connected {
		seen[a] = struct{}{}
	}
	for a := range priority {
		seen[a] = struct{}{}
	}
	for a := range exclude {
		seen[strings.TrimSpace(a)] = struct{}{}
	}

	e.discMu.RLock()
	discovered := append([]string(nil), e.discovered...)
	e.discMu.RUnlock()

	candidates := make([]string, 0, len(discovered)+len(e.app.AllServers))
	addCand := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		if _, ok := seen[addr]; ok {
			return
		}
		seen[addr] = struct{}{}
		candidates = append(candidates, addr)
	}
	for _, addr := range discovered {
		addCand(addr)
	}
	for _, addr := range e.app.AllServers {
		addCand(addr)
	}

	primary, demoted := make([]string, 0, len(candidates)), make([]string, 0, len(candidates))
	for _, addr := range candidates {
		if e.health != nil && !e.health.AllowConnect(addr) {
			demoted = append(demoted, addr)
			continue
		}
		primary = append(primary, addr)
	}
	if e.health != nil {
		sort.SliceStable(primary, func(i, j int) bool {
			return e.health.SortKey(primary[i]) < e.health.SortKey(primary[j])
		})
		sort.SliceStable(demoted, func(i, j int) bool {
			return e.health.SortKey(demoted[i]) < e.health.SortKey(demoted[j])
		})
	}

	out := make([]string, 0, need)
	for _, addr := range primary {
		out = append(out, addr)
		if len(out) >= need {
			return out
		}
	}
	for _, addr := range demoted {
		out = append(out, addr)
		if len(out) >= need {
			break
		}
	}
	return out
}

func filterAddrs(addrs []string, exclude map[string]struct{}) []string {
	if len(exclude) == 0 {
		return addrs
	}
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if _, skip := exclude[a]; skip {
			continue
		}
		out = append(out, a)
	}
	return out
}

// rotateNonPriorityServers disconnects up to `want` non-priority TCP servers so
// pickBackupServers can refill from server.met. Priority servers are never
// dropped — they remain the fast path for the next search pass.
func (e *Engine) rotateNonPriorityServers(want int) int {
	if e == nil || e.client == nil || want <= 0 {
		return 0
	}
	priority := make(map[string]struct{})
	for _, a := range e.app.PrioritySlice() {
		priority[strings.TrimSpace(a)] = struct{}{}
	}
	connected := e.connectedServerAddrs()
	drop := make([]string, 0, want)
	for _, addr := range connected {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		if _, keep := priority[addr]; keep {
			continue
		}
		drop = append(drop, addr)
		if len(drop) >= want {
			break
		}
	}
	for _, addr := range drop {
		e.client.DisconnectServer(addr)
		e.log.Info("enrich rotate: disconnected", "server", addr)
	}
	return len(drop)
}

// refreshDiscoveredServers downloads server.met and caches the addresses ranked
// by file count. Called from bootstrap so a search never pays for the download.
func (e *Engine) refreshDiscoveredServers() {
	if len(e.app.ServerMetURLs) == 0 {
		return
	}
	e.discFetchMu.Lock()
	defer e.discFetchMu.Unlock()
	list := e.ListServerMetAddresses(e.app.ServerMetURLs, 200)
	if list.Count == 0 {
		e.log.Warn("server.met produced no usable servers", "sources", len(e.app.ServerMetURLs))
		return
	}
	e.discMu.Lock()
	e.discovered = list.Addresses
	e.discMu.Unlock()
	e.discRefreshMu.Lock()
	e.lastDiscRefresh = time.Now()
	e.discRefreshMu.Unlock()
	e.log.Info("server.met cached", "servers", list.Count, "sources", len(e.app.ServerMetURLs))
}

// maybeRefreshDiscovered triggers an async server.met refresh for long searches
// when the cached ranking has gone stale, so enrich passes can reach new peers.
func (e *Engine) maybeRefreshDiscovered(minAge time.Duration) {
	if e == nil || e.app == nil || len(e.app.ServerMetURLs) == 0 {
		return
	}
	e.discRefreshMu.Lock()
	if !e.lastDiscRefresh.IsZero() && time.Since(e.lastDiscRefresh) < minAge {
		e.discRefreshMu.Unlock()
		return
	}
	e.lastDiscRefresh = time.Now()
	e.discRefreshMu.Unlock()
	go func() {
		e.log.Info("async server.met refresh for long search")
		e.refreshDiscoveredServers()
	}()
}

func (e *Engine) refreshLoop() {
	defer e.wg.Done()
	interval := e.app.RefreshInterval
	if interval <= 0 {
		interval = 8 * time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopCh:
			return
		case <-ticker.C:
			e.log.Info("periodic priority server re-bootstrap")
			e.bootstrapServers(true)
		}
	}
}

// bootstrapServers connects priority + backup servers so the first search is wide.
func (e *Engine) bootstrapServers(refresh bool) {
	priority := e.app.PrioritySlice()
	e.log.Info("connecting priority servers", "count", len(priority), "refresh", refresh)
	e.connectMany(priority, time.Time{})

	// Populate the ranked server pool once, off the search path.
	e.refreshDiscoveredServers()

	if backups := e.pickBackupServers(); len(backups) > 0 {
		e.log.Info("pre-warming backup servers", "count", len(backups))
		e.connectMany(backups, time.Time{})
	}
	e.logConnected()
}

// ApplyLive applies config changes that can take effect without process restart.
// Returns human-readable applied actions and fields that still need a restart.
func (e *Engine) ApplyLive(before config.App) (applied []string, needRestart []string) {
	if e == nil || e.app == nil {
		return nil, nil
	}
	after := e.app

	if before.ListenPort != after.ListenPort {
		needRestart = append(needRestart, "TCP 端口")
	}
	if before.UDPPort != after.UDPPort {
		needRestart = append(needRestart, "UDP 端口")
	}
	if before.EnableKAD != after.EnableKAD {
		needRestart = append(needRestart, "KAD")
	}
	if before.EnableUPnP != after.EnableUPnP {
		needRestart = append(needRestart, "UPnP")
	}

	if before.ProxyURL != after.ProxyURL {
		if redacted, err := proxyutil.Configure(after.ProxyURL); err != nil {
			e.log.Error("hot-apply proxy failed", "err", err)
		} else {
			ed2k.DialTCP = proxyutil.ED2KDialTCP
			if redacted == "" {
				applied = append(applied, "代理（已关闭）")
			} else {
				applied = append(applied, "代理")
			}
			e.log.Info("proxy hot-applied", "proxy", redacted)
		}
	}

	serversChanged := before.MaxPriorityServers != after.MaxPriorityServers ||
		before.MaxTotalServers != after.MaxTotalServers ||
		!equalStringSlices(before.Servers, after.Servers) ||
		!equalStringSlices(before.AllServers, after.AllServers) ||
		!equalStringSlices(before.ServerMetURLs, after.ServerMetURLs)
	if serversChanged {
		go e.bootstrapServers(true)
		applied = append(applied, "服务器连接")
	}

	if !equalStringSlices(before.NodesDatURLs, after.NodesDatURLs) && after.EnableKAD {
		urls := append([]string(nil), after.NodesDatURLs...)
		go func() {
			if err := e.client.LoadDHTNodesDat(urls...); err != nil {
				e.log.Warn("hot-load nodes.dat failed", "err", err)
				return
			}
			e.log.Info("nodes.dat hot-loaded", "sources", len(urls))
		}()
		applied = append(applied, "nodes.dat")
	}

	if before.DefaultWait != after.DefaultWait ||
		before.DefaultLimit != after.DefaultLimit ||
		before.MaxLimit != after.MaxLimit {
		applied = append(applied, "搜索默认值")
	}
	if before.RefreshInterval != after.RefreshInterval {
		applied = append(applied, "刷新间隔（下次周期起效）")
	}
	if before.Offline115.Enabled != after.Offline115.Enabled ||
		before.Offline115.Cookie != after.Offline115.Cookie ||
		before.Offline115.WPPathID != after.Offline115.WPPathID {
		applied = append(applied, "115 网盘")
	}

	return applied, needRestart
}

func equalStringSlices(a, b []string) bool {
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

// searchWarmupBudget bounds the connection warm-up that runs before a search
// starts. A pool that cannot be reached must not consume the caller's wait: with
// no backends the search fails immediately, so every second spent waiting for a
// handshake that will never land is pure latency added to the response.
//
// A healthy pool costs almost nothing here — connectMany returns as soon as a
// new handshake completes — so the budget only ever bites on a dead pool.
func searchWarmupBudget(wait time.Duration) time.Duration {
	budget := wait / 3
	if budget > 2*time.Second {
		budget = 2 * time.Second
	}
	if budget < 300*time.Millisecond {
		budget = 300 * time.Millisecond
	}
	return budget
}

// enrichWarmupBudget gives backup handshakes more time than the cold-start
// warm-up: enrich only pays off if at least one fresh TCP session lands.
func enrichWarmupBudget(remain time.Duration) time.Duration {
	budget := remain / 4
	if budget > 5*time.Second {
		budget = 5 * time.Second
	}
	if budget < 2*time.Second {
		budget = 2 * time.Second
	}
	if budget > remain/2 && remain > 0 {
		budget = remain / 2
	}
	return budget
}

// connectMany dials every address in parallel, then waits a bounded moment for
// the handshakes so callers see a populated pool. When deadline is set the wait
// is capped by it; the zero value means "use the default window".
func (e *Engine) connectMany(addrs []string, deadline time.Time) {
	e.connectManyCtx(context.Background(), addrs, deadline)
}

// connectManyCtx is connectMany with cancellation: a slow TCP dial to a dead
// server must not keep the search lock or block the caller past its budget.
func (e *Engine) connectManyCtx(ctx context.Context, addrs []string, deadline time.Time) {
	if len(addrs) == 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	before := len(e.connectedServerAddrs())
	attempted := make([]string, 0, len(addrs))
	var wg sync.WaitGroup
	for _, addr := range addrs {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		if e.health != nil && !e.health.AllowConnect(addr) {
			e.log.Info("server dial skipped (backoff)", "server", addr)
			continue
		}
		attempted = append(attempted, addr)
		wg.Add(1)
		go func(serverAddr string) {
			defer wg.Done()
			if err := e.client.Connect(serverAddr); err != nil {
				e.log.Warn("server connect failed", "server", serverAddr, "err", err)
				if e.health != nil {
					e.health.MarkTCPFail(serverAddr)
				}
				return
			}
			e.log.Info("server connect started", "server", serverAddr)
		}(addr)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	// Wait briefly for handshakes. Prefer seeing *new* connections when widening.
	window := 2 * time.Second
	if before > 0 {
		window = 1200 * time.Millisecond
	}
	if !deadline.IsZero() {
		if remaining := time.Until(deadline); remaining < window {
			window = remaining
		}
	}
	waitedFull := true
	allReturned := false
	if window > 0 {
		end := time.Now().Add(window)
		for time.Now().Before(end) {
			if ctx.Err() != nil {
				waitedFull = false
				break
			}
			select {
			case <-done:
				allReturned = true
			default:
			}
			n := len(e.connectedServerAddrs())
			if before == 0 && n > 0 {
				waitedFull = false
				break
			}
			if before > 0 && n > before {
				time.Sleep(200 * time.Millisecond)
				waitedFull = false
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !allReturned {
		select {
		case <-done:
			allReturned = true
		default:
		}
	}
	if ctx.Err() != nil {
		waitedFull = false
	}

	// Record handshake outcomes. Only demote on a full wait after all Connect
	// calls returned — early exit means other servers may still be handshaking
	// (don't punish high-Files like Sunrise, and never punish a still-dialing peer).
	if e.health != nil && len(attempted) > 0 {
		ok := e.connectedSet()
		for _, addr := range attempted {
			if _, yes := ok[addr]; yes {
				e.health.MarkOK(addr)
			} else if waitedFull && allReturned {
				e.health.MarkHandshakeTimeout(addr)
				e.log.Info("server handshake timeout — demoted, will retry later", "server", addr)
			}
		}
	}
}

func (e *Engine) logConnected() {
	connected := e.connectedServerAddrs()
	e.log.Info("ed2k servers ready",
		"connected", len(connected),
		"target", e.app.MaxTotalServers,
		"servers", strings.Join(connected, ","),
	)
}

// globalSearchTargets builds the UDP GlobSearch address list from server.met
// (ranked) plus configured lists. Connected servers are included as fillers so
// the UDP path always has up to `max` targets even when the TCP pool is full.
// skip drops the first N non-connected candidates so enrich passes fan out to
// a different slice of the met instead of re-hitting the same top ranks.
func (e *Engine) globalSearchTargets(max int, skip int) []string {
	if max <= 0 {
		max = 12
	}
	if skip < 0 {
		skip = 0
	}
	connected := e.connectedSet()
	seen := make(map[string]struct{}, max*2)
	out := make([]string, 0, max)
	skipped := 0
	appendUnique := func(addr string, allowConnected bool) bool {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return false
		}
		if !allowConnected {
			if _, ok := connected[addr]; ok {
				return false
			}
			if skipped < skip {
				skipped++
				return false
			}
		}
		if _, ok := seen[addr]; ok {
			return false
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
		return len(out) >= max
	}

	e.discMu.RLock()
	discovered := append([]string(nil), e.discovered...)
	e.discMu.RUnlock()

	pools := [][]string{discovered, e.app.AllServers, e.app.PrioritySlice()}
	for _, pool := range pools {
		for _, addr := range pool {
			if appendUnique(addr, false) {
				return out
			}
		}
	}
	for _, pool := range pools {
		for _, addr := range pool {
			if appendUnique(addr, true) {
				return out
			}
		}
	}
	return out
}

func sourceLabel(src ed2k.SearchResultSource) string {
	server := src&ed2k.SearchResultServer != 0
	kad := src&ed2k.SearchResultKAD != 0
	switch {
	case server && kad:
		return "both"
	case kad:
		return "kad"
	default:
		return "server"
	}
}

// toResult converts a core search hit into the API shape, backfilling the
// extension and file type from the filename when the protocol left them empty.
func toResult(r ed2k.SearchResult) Result {
	ext := normalizeExtension(r.Extension)
	if ext == "" {
		ext = deriveExtension(r.FileName)
	}
	fileType := strings.TrimSpace(r.FileType)
	if fileType == "" && ext != "" {
		fileType = deriveFileType(ext)
	}
	return Result{
		FileName:        r.FileName,
		FileSize:        r.FileSize,
		Hash:            r.Hash.String(),
		Sources:         r.Sources,
		CompleteSources: r.CompleteSources,
		Extension:       ext,
		FileType:        fileType,
		ED2K:            r.ED2KLink(),
		Source:          sourceLabel(r.Source),
	}
}

func containsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// resultKey identifies a hit for dedup; see ed2k.ResultKey.
func resultKey(r ed2k.SearchResult) string {
	return ed2k.ResultKey(r)
}

// searchPhase labels what the search is currently doing. The enrich flag wins
// because a second pass is a distinct, user-visible event; otherwise the
// session's busy flags say whether servers, KAD, or both are still answering.
func searchPhase(snap ed2k.SearchSnapshot, enrich bool) string {
	if enrich {
		return "enrich"
	}
	switch {
	case snap.ServerBusy && snap.GlobalBusy && snap.DHTBusy:
		return "local+global+kad"
	case snap.ServerBusy && snap.GlobalBusy:
		return "local+global"
	case snap.ServerBusy && snap.DHTBusy:
		return "local+kad"
	case snap.GlobalBusy && snap.DHTBusy:
		return "global+kad"
	case snap.ServerBusy:
		return "local"
	case snap.GlobalBusy:
		return "global"
	case snap.DHTBusy:
		return "kad"
	case snap.State == ed2k.SearchStateRunning:
		return "settling"
	default:
		return "searching"
	}
}

// progressEmitter turns polled snapshots into throttled SearchProgress frames.
//
// Two properties matter and are covered by tests:
//
//   - No result is ever dropped. A key is recorded as sent only when a frame
//     containing it is actually handed to emit, so a tick that gets coalesced
//     away simply re-sends the same delta next time.
//   - The client keeps seeing progress. When no new hit arrives, a bare
//     heartbeat frame still goes out every streamHeartbeatInterval so the UI
//     elapsed timer never looks frozen.
//
// A nil *progressEmitter is valid and inert, which is how the non-streaming
// Search path (emit == nil) avoids branching everywhere.
type progressEmitter struct {
	emit    func(SearchProgress) error
	query   string
	limit   int
	started time.Time

	sent     map[string]struct{}
	lastEmit time.Time
	err      error

	strategy string
	failover bool
	enrich   bool
}

func newProgressEmitter(emit func(SearchProgress) error, query string, limit int, started time.Time) *progressEmitter {
	if emit == nil {
		return nil
	}
	return &progressEmitter{
		emit:     emit,
		query:    query,
		limit:    limit,
		started:  started,
		sent:     make(map[string]struct{}),
		strategy: "local+global+kad",
	}
}

// setStrategy overrides the reported strategy label (used by fixed search modes).
func (p *progressEmitter) setStrategy(label string) {
	if p == nil || label == "" {
		return
	}
	p.strategy = label
}

// enterEnrich switches the reported phase to the second (failover) pass.
func (p *progressEmitter) enterEnrich() {
	if p == nil {
		return
	}
	p.enrich = true
	p.strategy = "failover+backup"
	p.failover = true
}

// markNoServers records that the search started with no connected server, so
// every frame already reports the failover strategy.
func (p *progressEmitter) markNoServers() {
	if p == nil {
		return
	}
	p.strategy = "failover+backup"
	p.failover = true
}

func (p *progressEmitter) strategyLabel() (string, bool) {
	if p == nil {
		return "local+global+kad", false
	}
	return p.strategy, p.failover
}

func (p *progressEmitter) failed() bool {
	return p != nil && p.err != nil
}

func (p *progressEmitter) errValue() error {
	if p == nil {
		return nil
	}
	return p.err
}

// push forwards the hits the client has not seen yet in `cur`. `now` is
// injected so the throttling rules are testable without sleeping.
func (p *progressEmitter) push(cur ed2k.SearchSnapshot, now time.Time) {
	if p == nil || p.err != nil {
		return
	}
	since := now.Sub(p.lastEmit)

	var (
		delta []Result
		keys  []string
	)
	for _, r := range cur.Results {
		key := resultKey(r)
		if _, ok := p.sent[key]; ok {
			continue
		}
		keys = append(keys, key)
		delta = append(delta, toResult(r))
	}

	switch {
	case len(delta) > 0 && since >= streamEmitInterval:
	case len(delta) > 0:
		return // too soon since the last frame — coalesce into the next tick
	case since >= streamHeartbeatInterval:
		// No new hits, but keep the client's progress timer alive.
	default:
		return
	}

	for _, key := range keys {
		p.sent[key] = struct{}{}
	}
	p.lastEmit = now
	p.err = p.emit(SearchProgress{
		Query:     p.query,
		Phase:     searchPhase(cur, p.enrich),
		State:     string(cur.State),
		Delta:     delta,
		Count:     len(p.sent),
		Limit:     p.limit,
		ElapsedMs: now.Sub(p.started).Milliseconds(),
		Strategy:  p.strategy,
		Failover:  p.failover,
	})
}

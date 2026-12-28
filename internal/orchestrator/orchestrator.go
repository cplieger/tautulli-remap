// Package orchestrator coordinates the tautulli-remap workflow, driving
// history collection, a guarded read of the Plex library, stale-key
// detection, matching, and metadata updates across the Tautulli and Plex APIs.
package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/cplieger/go/outbound/httpclient"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/textsafe/v2"
	"github.com/cplieger/tautulli-remap/internal/config"
	"github.com/cplieger/tautulli-remap/internal/plex"
	"github.com/cplieger/tautulli-remap/internal/remap"
	"github.com/cplieger/tautulli-remap/internal/state"
	"github.com/cplieger/tautulli-remap/internal/tautulli"
	"golang.org/x/sync/errgroup"
)

const (
	maxConsecutiveFailures = 10
	plexParallelism        = 8
)

// defaultRunLockPath is the flock(2) lock file serializing remap passes
// across processes: the resident process and every `docker exec … trigger`
// child contend on the same container-private /tmp tmpfs path.
const defaultRunLockPath = "/tmp/.remap.lock"

// historyPageSize is the number of Tautulli history rows requested per page;
// the pagination cursor advances by the same amount.
const historyPageSize = 1000

// circuitBreaker tracks consecutive failures and trips when the threshold is reached.
type circuitBreaker struct {
	threshold   int
	consecutive int
}

// newCircuitBreaker creates a breaker that trips after threshold consecutive failures.
func newCircuitBreaker(threshold int) *circuitBreaker {
	return &circuitBreaker{threshold: threshold}
}

// record registers a success (ok=true) or failure (ok=false) and reports whether the breaker has tripped.
func (cb *circuitBreaker) record(ok bool) bool {
	if ok {
		cb.consecutive = 0
		return false
	}
	cb.consecutive++
	return cb.consecutive >= cb.threshold
}

// defaultPaginationDelay is the default pause between history pages.
const defaultPaginationDelay = 500 * time.Millisecond

// schedulerUnhealthyThreshold is the number of consecutive failed scheduled
// runs RunScheduler tolerates before reporting itself unhealthy.
// Damps transient Plex/Tautulli blips so a single failed run does not flap
// the container.
const schedulerUnhealthyThreshold = 3

// PlexClient defines the interface for Plex API interactions, shaped by
// what the orchestrator needs.
type PlexClient interface {
	Identity(ctx context.Context) (string, error)
	LibrarySections(ctx context.Context) ([]remap.Section, error)
	LibraryAll(ctx context.Context, sectionKey string) ([]remap.LibItem, error)
	ResolveEpisodeShow(ctx context.Context, episodeGUID string) (string, error)
}

// TautulliClient defines the interface for Tautulli API interactions, shaped
// by what the orchestrator needs.
type TautulliClient interface {
	Backup(ctx context.Context) error
	GetHistory(ctx context.Context, params url.Values) (*tautulli.HistoryPage, error)
	UpdateMetadata(ctx context.Context, oldKey, newKey string, mediaType remap.MediaType) error
	DeleteRecentlyAdded(ctx context.Context) error
}

// Orchestrator coordinates the remap workflow.
type Orchestrator struct {
	plex     PlexClient
	tautulli TautulliClient
	cfg      *config.Config

	// RunLockPath is the cross-process run lock file. Empty uses the default.
	RunLockPath string

	// StatePath is the state file; the caller sets it before Run.
	StatePath string

	// PaginationDelay is the pause between history pages. Zero uses the default.
	PaginationDelay time.Duration
}

// New creates a new Orchestrator.
func New(p PlexClient, t TautulliClient, cfg *config.Config) *Orchestrator {
	return &Orchestrator{plex: p, tautulli: t, cfg: cfg}
}

// createBackup makes a Tautulli backup before any mutation; skipped (and
// reports success) in dry-run mode. In live mode a failed backup returns
// false so the caller aborts without mutating Tautulli — there would be no
// recovery point.
func (o *Orchestrator) createBackup(ctx context.Context) bool {
	if o.cfg.DryRun {
		slog.Info("dry run enabled, skipping backup")
		return true
	}
	slog.Info("creating Tautulli backup")
	if err := o.tautulli.Backup(ctx); err != nil {
		if ctx.Err() != nil {
			slog.Info("backup interrupted by shutdown; aborting run", "cause", context.Cause(ctx))
		} else {
			slog.Error("backup failed; aborting run without mutating Tautulli (no recovery point)",
				"error", err)
		}
		return false
	}
	return true
}

// Run executes the remap workflow. Returns true on success.
//
// A cross-process flock serializes passes (the scheduled loop, an Ofelia
// job-exec trigger, and a manual `docker exec … trigger` all run Run in
// potentially separate processes sharing /tmp; Ofelia's no-overlap covers
// only its own job). A pass that finds the lock held refuses immediately,
// before any Tautulli or Plex call, and reports failure. The identity read
// that follows the lock is the pass's first call to either service.
func (o *Orchestrator) Run(ctx context.Context) bool {
	lock, ok := o.acquireRunLock()
	if !ok {
		return false
	}
	defer lock.Unlock()

	saved, ok := o.loadState(ctx)
	if !ok {
		return false
	}
	machineID, ok := o.plexReached(ctx)
	if !ok {
		return false
	}
	saved, ok = o.pinnedServer(ctx, saved, machineID)
	if !ok {
		return false
	}

	// Step 1: Collect items from Tautulli history
	slog.Info("step 1: collecting items from Tautulli history")
	tautulliItems, episodeGUIDsCaptured := o.collectTautulliItems(ctx)
	if tautulliItems == nil {
		return false
	}
	slog.Info("step 1 done",
		"unique_items", len(tautulliItems),
		"episode_guids_captured", episodeGUIDsCaptured)
	if ctx.Err() != nil {
		slog.Info("run cancelled after history collection", "cause", context.Cause(ctx))
		return false
	}

	if len(tautulliItems) == 0 {
		return o.nothingToRemap(0)
	}

	idx, ok := o.readLibrary(ctx, saved)
	if !ok {
		return false
	}
	stale := findStaleKeys(tautulliItems, idx.Held)
	slog.Info("step 2 done", "stale", len(stale), "total", len(tautulliItems))
	if len(stale) == 0 {
		return o.nothingToRemap(len(tautulliItems))
	}

	return o.remapStale(ctx, idx, stale, len(tautulliItems))
}

// nothingToRemap ends a pass that found no stale key among historyCount
// history entries, which is a success.
func (o *Orchestrator) nothingToRemap(historyCount int) bool {
	slog.Info("no stale rating keys to act on, nothing to remap")
	logScanComplete(historyCount, 0, 0, 0, 0, 0, o.cfg.DryRun)
	return true
}

// loadState reads the state file. ok=false (reason logged) fails the pass;
// the file is left as it is.
func (o *Orchestrator) loadState(ctx context.Context) (state.State, bool) {
	saved, err := state.Load(ctx, o.StatePath)
	if err != nil {
		if ctx.Err() != nil {
			slog.Info("run cancelled before reading the state file", "cause", context.Cause(ctx))
		} else {
			slog.Error("cannot read the state file; remove it to start over",
				"state", o.StatePath, "error", err)
		}
		return state.State{}, false
	}
	return saved, true
}

// pinnedServer returns the state with machineID pinned: on first contact it
// saves the pin, and against a pin it requires the same server. The pin
// exists because a library walk does not say which server answered (plexapi
// docs/how-it-works.md "Errors"), and another server's library would read
// every history key as stale. ok=false (reason logged) fails the pass before
// step 1.
func (o *Orchestrator) pinnedServer(ctx context.Context, saved state.State, machineID string) (state.State, bool) {
	switch saved.MachineIdentifier {
	case machineID:
		return saved, true
	case "":
		pinned := state.State{MachineIdentifier: machineID}
		if !o.saveState(ctx, pinned) {
			return state.State{}, false
		}
		slog.Info("pinned this Plex server", "machine_identifier", machineID, "state", o.StatePath)
		return pinned, true
	}
	slog.Error("Plex answered as another server than the one this app pinned; changing nothing. "+
		"If PLEX_URL now points at the server you want, remove state.json from the /config volume",
		"pinned", saved.MachineIdentifier, "answered", machineID, "state", o.StatePath)
	return state.State{}, false
}

// readLibrary reads every movie and show section, refuses a library that
// lists nothing or shrank since the saved state (state.Shrunk owns the rule),
// then saves the new sizes beside the pin. ok=false (reason logged) stops the
// pass before any match or write and leaves the state file as it was.
func (o *Orchestrator) readLibrary(ctx context.Context, saved state.State) (remap.Index, bool) {
	slog.Info("step 2: reading every Plex movie and show library")
	idx, ok := o.buildIndex(ctx)
	if !ok {
		return remap.Index{}, false
	}
	now := make(map[string]state.Library, len(idx.Sections))
	for key, sec := range idx.Sections {
		now[key] = state.Library{Title: sec.Title.Raw(), Items: sec.Items}
	}
	if shrunk := state.Shrunk(saved.Libraries, now); len(shrunk) > 0 {
		o.logShrunk(shrunk)
		return remap.Index{}, false
	}
	if idx.Empty() {
		slog.Error("Plex library index is empty, cannot match stale items")
		return remap.Index{}, false
	}
	if !o.saveState(ctx, state.State{MachineIdentifier: saved.MachineIdentifier, Libraries: now}) {
		return remap.Index{}, false
	}
	return idx, true
}

// logShrunk logs each library state.Shrunk reported, then why the pass stops
// and what clears it: a library that lists nothing stays refused until it
// lists an item, so removing the state file does not clear it.
func (o *Orchestrator) logShrunk(shrunk []state.Shrink) {
	var empty, fewer bool
	for _, s := range shrunk {
		title := textsafe.NewUntrusted(s.Title)
		if s.Listed && s.Now == 0 {
			empty = true
			slog.Warn("Plex library lists no items", "library", title, "key", s.Key, "last_items", s.Last)
			continue
		}
		fewer = true
		slog.Warn("Plex library shrank since the last pass",
			"library", title, "key", s.Key, "last_items", s.Last, "now_items", s.Now)
	}
	if empty {
		slog.Error("a Plex movie or show library lists no items; changing nothing. " +
			"Check that its storage is mounted; remove from Plex a library you keep empty")
	}
	if fewer {
		slog.Error("a Plex library lists far fewer items than at the last pass; changing nothing. "+
			"If the change is real, remove state.json from the /config volume",
			"state", o.StatePath)
	}
}

// saveState writes s to the state file. ok=false (reason logged) fails the
// pass.
func (o *Orchestrator) saveState(ctx context.Context, s state.State) bool {
	err := state.Save(ctx, o.StatePath, s)
	if err == nil {
		return true
	}
	if ctx.Err() != nil {
		slog.Info("run cancelled while saving the state file", "cause", context.Cause(ctx))
	} else {
		slog.Error("cannot save the state file; check that the /config volume is writable",
			"state", o.StatePath, "error", err)
	}
	return false
}

// plexReached returns the machine identifier Plex answered its identity read
// with, the pass's first network call; ok=false means the reason is logged.
// The app refuses to start without a Plex token, so a pass that asked Plex
// nothing would report a clean verdict over a wrong address or a revoked
// token, and the deployment's only alert reads that verdict. A refused
// request and an answer that is not Plex's name the credential and the
// address, a server fault names neither.
func (o *Orchestrator) plexReached(ctx context.Context) (machineID string, ok bool) {
	machineID, err := o.plex.Identity(ctx)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			slog.Info("Plex identity read interrupted by shutdown", "cause", context.Cause(ctx))
		case errors.Is(err, plex.ErrConfig):
			slog.Error("Plex refused the identity read or did not answer as Plex; check PLEX_URL and PLEX_TOKEN",
				"error", err)
		default:
			slog.Error("cannot reach Plex", "error", err)
		}
		return "", false
	}
	slog.Info("Plex reached", "machine_identifier", machineID)
	return machineID, true
}

// remapStale carries one pass's stale set through steps 3 to 6 (resolve,
// match, backup, write, clear) against idx, the library readLibrary accepted,
// and returns the pass verdict. It deletes from stale each key it finds Plex
// still holds. historyCount is the number of history entries the pass read,
// for the summary line.
func (o *Orchestrator) remapStale(ctx context.Context, idx remap.Index, stale map[string]remap.TautulliEntry, historyCount int) bool {
	// Step 3: resolve stale shows to their current key via episode GUID —
	// exact and collision-free; the index heuristics below remain as
	// fallbacks for movies and legacy shows.
	slog.Info("step 3: resolving shows via episode GUID")
	resolved, unresolved, present := o.resolveStaleShows(ctx, stale)
	for _, key := range present {
		delete(stale, key)
	}

	// Step 4: Match stale items
	slog.Info("step 4: matching stale items")
	toMatch, withheld := withholdUnresolved(stale, unresolved)
	matched, unmatched := remap.MatchStaleItems(toMatch, resolved, idx,
		remap.Fallbacks{TitleYear: o.cfg.FallbackTitleYear, TitleOnly: o.cfg.FallbackTitleOnly})
	unmatched = append(unmatched, withheld...)
	if len(matched) > 0 {
		var ok bool
		if matched, ok = o.confirmAbsent(ctx, stale, matched); !ok {
			return false
		}
	}

	// Backup, deferred until at least one mapping is ready so a
	// pass with nothing to mutate never spends one. It still precedes the
	// first write (applyRemappings and the recently-added clear).
	if len(matched) > 0 && !o.createBackup(ctx) {
		return false
	}

	// Step 5: Apply remappings
	updated, failed, aborted := o.applyRemappings(ctx, matched, unmatched)

	// A shutdown during apply must not report success: applyMatched returns
	// aborted=false on cancellation, so without this guard failed==0 would
	// read as a successful pass.
	if ctx.Err() != nil {
		slog.Info("run cancelled during remap phase", "cause", context.Cause(ctx))
		return false
	}

	// Step 6: Clear recently added (see clearIfNeeded for the policy).
	cleared := o.clearIfNeeded(ctx, updated, len(matched))

	logScanComplete(historyCount, len(stale), len(matched), len(unmatched), updated, failed, o.cfg.DryRun)

	return passOutcome{updated: updated, failed: failed, aborted: aborted, cleared: cleared}.succeeded()
}

// confirmAbsent reads the library again and drops from matched, and from
// stale, each entry whose old key that read lists: a complete walk can miss a
// row deleted while another arrives, and plexapi's remedy is a second read
// (plexapi docs/walks.md "Paging by offset"). ok=false (reason logged) fails
// the pass.
func (o *Orchestrator) confirmAbsent(
	ctx context.Context,
	stale map[string]remap.TautulliEntry,
	matched []remap.MatchResult,
) ([]remap.MatchResult, bool) {
	slog.Info("reading the Plex library again before the first change")
	again, ok := o.buildIndex(ctx)
	if !ok {
		return nil, false
	}
	kept := make([]remap.MatchResult, 0, len(matched))
	for i := range matched {
		if _, listed := again.Held[matched[i].OldKey]; listed {
			delete(stale, matched[i].OldKey)
			continue
		}
		kept = append(kept, matched[i])
	}
	if dropped := len(matched) - len(kept); dropped > 0 {
		slog.Warn("the second library read lists stale keys the first read missed; leaving them alone",
			"count", dropped)
	}
	return kept, true
}

// passOutcome is one pass's write tally, as its verdict reads it.
type passOutcome struct {
	updated int
	failed  int
	aborted bool
	cleared bool
}

// succeeded reports whether the pass counts as a success. Nothing failed, or
// at least one update landed: a partial remap made progress and must not flap
// the health verdict, and failing a pass of 499 updates and one failure every
// night is worse than reporting the poisoned item once it becomes a pass's
// only work. A tripped circuit breaker or a failed recently-added clear
// always fails the pass.
func (p passOutcome) succeeded() bool {
	return !p.aborted && p.cleared && (p.failed == 0 || p.updated > 0)
}

// acquireRunLock takes the cross-process run lock. ok=false (with the reason
// already logged) means another pass is in flight or the lock file is broken;
// either way the caller must not proceed. The returned lock is non-nil only
// when ok is true.
func (o *Orchestrator) acquireRunLock() (*scheduler.Lock, bool) {
	lock, ok, err := scheduler.TryLock(o.runLockPath())
	if err != nil {
		slog.Error("cannot acquire run lock", "path", o.runLockPath(), "error", err)
		return nil, false
	}
	if !ok {
		logRunRefused(o.runLockPath())
		return nil, false
	}
	return lock, true
}

// clearIfNeeded runs the recently-added clear when the pass's outcome calls
// for it: live mode clears only when an update landed (idempotency), and
// dry-run previews the clear when matches exist so the preview does not hide
// a mutation a live run performs. Returns false when a needed clear failed.
func (o *Orchestrator) clearIfNeeded(ctx context.Context, updated, matched int) bool {
	switch {
	case updated > 0:
		return o.clearRecentlyAdded(ctx)
	case o.cfg.DryRun && matched > 0:
		return o.clearRecentlyAdded(ctx)
	default:
		slog.Info("skipping clear recently added", "reason", "no_updates")
		return true
	}
}

// runLockPath returns the configured run lock path or the default.
func (o *Orchestrator) runLockPath() string {
	if o.RunLockPath != "" {
		return o.RunLockPath
	}
	return defaultRunLockPath
}

// logRunRefused logs the refusal of an overlapping pass, including how long
// the current holder has been running when the lock file's holder timestamp
// is readable (observability only; correctness never depends on it).
func logRunRefused(path string) {
	if since, known := scheduler.ReadHolder(path); known {
		slog.Warn("another remap pass is already running; refusing overlapping run",
			"lock", path, "holder_age", time.Since(since).Round(time.Second).String())
		return
	}
	slog.Warn("another remap pass is already running; refusing overlapping run", "lock", path)
}

// buildIndex reads every movie and show section into the index detection and
// matching use. Returns ok=false (reason logged) when the run must abort
// before either: context cancellation or any failed library section.
func (o *Orchestrator) buildIndex(ctx context.Context) (remap.Index, bool) {
	idx, failedSections := remap.BuildPlexIndex(ctx, o.plex, plexParallelism)
	if ctx.Err() != nil {
		slog.Info("run cancelled during plex indexing", "cause", context.Cause(ctx))
		return remap.Index{}, false
	}
	// A partial outage yields a non-empty but incomplete index: a stale item
	// whose correct entry lived in a failed section could false-match a
	// same-title+year twin elsewhere.
	if failedSections > 0 {
		slog.Error("aborting run: Plex returned errors for some library sections",
			"failed_sections", failedSections)
		return remap.Index{}, false
	}
	return idx, true
}

// RunScheduler implements the long-running scheduled mode: a pass at start,
// then one RemapInterval after each pass ends, until ctx ends. It reports its
// health verdict through setHealthy.
func (o *Orchestrator) RunScheduler(ctx context.Context, setHealthy func(bool)) {
	cadence := scheduler.Scheduled(o.cfg.RemapInterval)
	interval, _ := cadence.Every()
	slog.Info("scheduled mode", "interval", interval)

	setHealthy(true)

	failures := 0
	doRun := func(ctx context.Context) {
		ok := o.Run(ctx)
		if ctx.Err() != nil {
			// Shutdown interrupted the run; don't count it toward the
			// damping threshold or change the verdict (the caller drains it).
			return
		}
		if ok {
			failures = 0
			setHealthy(true)
			slog.Info("run complete",
				"next_run_at", time.Now().Add(interval).UTC().Format(time.RFC3339))
			return
		}
		failures++
		slog.Warn("run failed",
			"consecutive_failures", failures,
			"retry_in", interval)
		if failures >= schedulerUnhealthyThreshold {
			setHealthy(false)
		}
	}

	// A zero Last runs the first pass at once: the app keeps no last-run stamp.
	scheduler.RunLoop(ctx, doRun, scheduler.LoopOptions{Cadence: cadence})
	slog.Info("shutting down", "mode", "scheduled", "cause", context.Cause(ctx))
}

// collectTautulliItems retrieves all unique items from Tautulli watch history,
// returning a map of rating key to entry. Episodes are stored under their
// grandparent (show) key; their episode-scoped plex:// GUIDs are retained on
// the show entry (for later resolution) and counted in episodeGUIDsCaptured.
func (o *Orchestrator) collectTautulliItems(ctx context.Context) (items map[string]remap.TautulliEntry, episodeGUIDsCaptured int) {
	items = map[string]remap.TautulliEntry{}
	start := 0
	total := -1
	processed := 0

	for {
		page, ok := o.fetchHistoryPage(ctx, start)
		if !ok {
			return nil, 0
		}

		if total < 0 {
			total = page.RecordsFiltered
			slog.Info("total history records", "count", total)
			if total > o.maxHistoryRecords() {
				slog.Error("history record count exceeds sanity cap; raise MAX_HISTORY_RECORDS if this history is genuine",
					"count", total, "max", o.maxHistoryRecords())
				return nil, 0
			}
		}

		if len(page.Rows) == 0 {
			break
		}

		episodeGUIDsCaptured += addHistoryPage(page, items)
		processed += len(page.Rows)

		start += historyPageSize
		if start >= total {
			break
		}
		slog.Info("progress", "processed", processed, "total", total, "unique_keys", len(items))
		if err := httpclient.SleepCtx(ctx, o.paginationDelay()); err != nil {
			return nil, 0
		}
	}

	return items, episodeGUIDsCaptured
}

// fetchHistoryPage requests one page of Tautulli history starting at start. On
// error it logs (distinguishing shutdown from a real failure) and returns
// ok=false so the caller stops paginating.
func (o *Orchestrator) fetchHistoryPage(ctx context.Context, start int) (*tautulli.HistoryPage, bool) {
	params := url.Values{
		"grouping":         {"0"},
		"include_activity": {"0"},
		"media_type":       {"movie,episode"},
		"order_column":     {"date"},
		"order_dir":        {"desc"},
		"start":            {strconv.Itoa(start)},
		"length":           {strconv.Itoa(historyPageSize)},
	}
	page, err := o.tautulli.GetHistory(ctx, params)
	if err != nil {
		if ctx.Err() != nil {
			slog.Info("history collection interrupted by shutdown", "cause", context.Cause(ctx))
		} else {
			slog.Error("failed to get history", "error", err)
		}
		return nil, false
	}
	return page, true
}

// addHistoryPage processes one page of Tautulli history rows into items,
// returning the number of episode GUIDs captured for later show resolution.
func addHistoryPage(page *tautulli.HistoryPage, items map[string]remap.TautulliEntry) int {
	captured := 0
	for i := range page.Rows {
		if remap.ProcessHistoryRow(&page.Rows[i], items) {
			captured++
		}
	}
	return captured
}

// findStaleKeys returns the history entries whose key is not in held. The
// caller owns that held comes from a walk readLibrary accepted: plexapi reads
// absence only from a complete listing walk against a pinned server, never
// from a by-key answer (plexapi docs/how-it-works.md "Errors").
func findStaleKeys(items map[string]remap.TautulliEntry, held map[string]struct{}) map[string]remap.TautulliEntry {
	stale := map[string]remap.TautulliEntry{}
	for key, item := range items {
		if _, listed := held[key]; !listed {
			stale[key] = item
		}
	}
	return stale
}

// resolveStaleShows resolves stale Show entries to their current Plex rating
// key through one of their retained episode GUIDs. Movies and shows without
// episode GUIDs are skipped. It also returns the stale keys whose resolution
// errored: Plex would not name their show, so the caller must keep them away
// from the title heuristics. A lookup error, an outage included, withholds
// that show and never fails the pass. present holds the keys Plex resolved
// to themselves: Plex holds that show, so the key is not stale.
func (o *Orchestrator) resolveStaleShows(ctx context.Context, stale map[string]remap.TautulliEntry) (resolved map[string]string, unresolved, present []string) {
	var mu sync.Mutex
	resolved = map[string]string{}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(plexParallelism)

	for oldKey, item := range stale {
		if item.MediaType != remap.Show || len(item.EpisodeGUIDs) == 0 {
			continue
		}
		g.Go(func() error {
			if gctx.Err() != nil {
				return nil
			}
			newKey, err := o.resolveOneShow(gctx, item.EpisodeGUIDs)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				unresolved = append(unresolved, oldKey)
			case newKey == oldKey:
				present = append(present, oldKey)
			case newKey != "":
				resolved[oldKey] = newKey
			}
			return nil
		})
	}
	_ = g.Wait()

	if len(resolved) > 0 {
		slog.Info("resolved shows via episode GUID", "count", len(resolved))
	}
	if len(unresolved) > 0 {
		slog.Warn("Plex would not name the show behind these stale keys; leaving them unmatched rather than matching them by title",
			"count", len(unresolved))
	}
	if len(present) > 0 {
		slog.Info("Plex's episode GUID search lists these stale shows under their recorded key; leaving them alone",
			"count", len(present))
	}
	return resolved, unresolved, present
}

// withholdUnresolved splits stale into the entries the matcher may decide and
// the unresolved ones reported unmatched. Plex refused to name their show, so
// the title-and-year and title-only fallbacks would pick one by title, which
// is the guess the resolution declined to make.
func withholdUnresolved(
	stale map[string]remap.TautulliEntry,
	unresolved []string,
) (map[string]remap.TautulliEntry, []remap.UnmatchResult) {
	if len(unresolved) == 0 {
		return stale, nil
	}
	toMatch := make(map[string]remap.TautulliEntry, len(stale)-len(unresolved))
	for key, item := range stale {
		if !slices.Contains(unresolved, key) {
			toMatch[key] = item
		}
	}
	withheld := make([]remap.UnmatchResult, 0, len(unresolved))
	for _, key := range unresolved {
		item := stale[key]
		withheld = append(withheld, remap.UnmatchResult{
			Title: item.Title, Year: item.Year, OldKey: key, MediaType: item.MediaType,
		})
	}
	return toMatch, withheld
}

// resolveOneShow tries each episode GUID in turn and returns the first show
// rating key one resolves to. With no key resolved it returns the first error
// a lookup reported, so the caller never reads "Plex refused to name the
// show" as "no show matched": the library declines to choose between two
// shows, and the title heuristics would then choose anyway. A shutdown is not
// a lookup error: it ends the walk and reports only what a live lookup already
// reported, so a cut-off request is never read as a refusal by Plex.
func (o *Orchestrator) resolveOneShow(ctx context.Context, episodeGUIDs []string) (string, error) {
	var firstErr error
	for _, guid := range episodeGUIDs {
		if ctx.Err() != nil {
			return "", firstErr
		}
		showKey, err := o.plex.ResolveEpisodeShow(ctx, guid)
		if err != nil {
			if ctx.Err() != nil {
				return "", firstErr
			}
			slog.Warn("episode GUID resolution failed", "guid", guid, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if showKey != "" {
			return showKey, nil
		}
	}
	return "", firstErr
}

// applyRemappings updates Tautulli metadata for each matched item and logs
// all unmatched items. Returns the count of successfully updated records, the
// count of failures, and whether the run was aborted by the consecutive-
// failure circuit breaker. In dry-run mode it logs what would change without
// writing to Tautulli.
func (o *Orchestrator) applyRemappings(
	ctx context.Context,
	matched []remap.MatchResult,
	unmatched []remap.UnmatchResult,
) (updated, failed int, aborted bool) {
	logUnmatched(unmatched)

	if len(matched) == 0 {
		slog.Info("no matches found for stale items")
		return 0, 0, false
	}

	if o.cfg.DryRun {
		slog.Info("dry run: would remap items", "count", len(matched))
	} else {
		slog.Info("remapping items", "count", len(matched))
	}

	return o.applyMatched(ctx, matched)
}

// logUnmatched logs every stale item that no strategy could match.
func logUnmatched(unmatched []remap.UnmatchResult) {
	if len(unmatched) == 0 {
		return
	}
	slog.Info("unmatched items", "count", len(unmatched))
	for _, u := range unmatched {
		slog.Warn("no match",
			"title", u.Title, "year", u.Year, "type", u.MediaType, "key", u.OldKey)
	}
}

// logScanComplete emits the end-of-run summary line. Both the nothing-to-remap
// early return and the full-run path log through it so the field set stays in a
// single place.
func logScanComplete(total, stale, matched, unmatched, updated, failed int, dryRun bool) {
	slog.Info("scan complete",
		"total", total,
		"stale", stale,
		"matched", matched,
		"unmatched", unmatched,
		"updated", updated,
		"failed", failed,
		"dry_run", dryRun)
}

// logRemap emits the per-item remap line. A title-only match may land on an
// entry with a different year; the transition rides a dedicated matched_year
// field appended only when it is informative (Method stays a closed enum).
func (o *Orchestrator) logRemap(m *remap.MatchResult) {
	attrs := []any{
		"title", m.Title, "year", m.Year, "type", m.MediaType,
		"old_key", m.OldKey, "new_key", m.NewKey,
		"method", m.Method, "dry_run", o.cfg.DryRun,
	}
	if m.MatchedYear != "" && m.MatchedYear != m.Year {
		attrs = append(attrs, "matched_year", m.MatchedYear)
	}
	slog.Info("remap", attrs...)
}

// applyMatched updates Tautulli metadata for each matched item, honoring
// dry-run mode, context cancellation, and the consecutive-failure circuit
// breaker. Returns the counts of updated and failed records, and whether the
// breaker tripped (aborted), which fails the run regardless of progress.
func (o *Orchestrator) applyMatched(ctx context.Context, matched []remap.MatchResult) (updated, failed int, aborted bool) {
	breaker := newCircuitBreaker(maxConsecutiveFailures)
	for i := range matched {
		m := &matched[i]
		o.logRemap(m)
		if o.cfg.DryRun {
			continue
		}
		if ctx.Err() != nil {
			slog.Warn("remapping interrupted", "remaining", len(matched)-i)
			break
		}
		if err := o.tautulli.UpdateMetadata(ctx, m.OldKey, m.NewKey, m.MediaType); err != nil {
			if ctx.Err() != nil {
				slog.Warn("remapping interrupted", "remaining", len(matched)-i)
				break
			}
			slog.Error("remap failed",
				"title", m.Title, "old_key", m.OldKey, "error", err)
			failed++
			if breaker.record(false) {
				slog.Error("aborting remap phase",
					"reason", "too_many_consecutive_failures",
					"consecutive", breaker.consecutive,
					"remaining", len(matched)-i-1)
				return updated, failed, true
			}
			continue
		}
		updated++
		breaker.record(true)
	}
	return updated, failed, false
}

// clearRecentlyAdded removes all entries from Tautulli's recently-added table
// to prevent stale entries from appearing in the UI after a remap. No-op in
// dry-run mode. Returns false when the live clear failed, so the run result
// reflects the incomplete cleanup rather than silently reporting success.
func (o *Orchestrator) clearRecentlyAdded(ctx context.Context) bool {
	if o.cfg.DryRun {
		slog.Info("(dry run) would clear recently added items")
		return true
	}
	slog.Info("clearing recently added items")
	if err := o.tautulli.DeleteRecentlyAdded(ctx); err != nil {
		if ctx.Err() != nil {
			slog.Info("clear recently added interrupted by shutdown", "cause", context.Cause(ctx))
		} else {
			slog.Error("failed to clear recently added", "error", err)
		}
		return false
	}
	return true
}

// paginationDelay returns the configured pagination delay or the default.
func (o *Orchestrator) paginationDelay() time.Duration {
	if o.PaginationDelay > 0 {
		return o.PaginationDelay
	}
	return defaultPaginationDelay
}

// maxHistoryRecords returns the configured history sanity cap, falling back
// to the default when the config carries no positive value (a zero-value
// Config must not abort every run at the first page).
func (o *Orchestrator) maxHistoryRecords() int {
	if o.cfg.MaxHistoryRecords > 0 {
		return o.cfg.MaxHistoryRecords
	}
	return config.DefaultMaxHistoryRecords
}

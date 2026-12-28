package orchestrator

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/go/textsafe/v2"
	"github.com/cplieger/tautulli-remap/internal/config"
	"github.com/cplieger/tautulli-remap/internal/plex"
	"github.com/cplieger/tautulli-remap/internal/remap"
	"github.com/cplieger/tautulli-remap/internal/state"
	"github.com/cplieger/tautulli-remap/internal/tautulli"
)

// --- Fake implementations for unit tests ---

type fakePlex struct{}

// plexIdentity is the Plex identity answer (GET /) every pass reads.
const plexIdentity = `{"MediaContainer":{"machineIdentifier":"test-machine","friendlyName":"Test Plex"}}`

func (*fakePlex) Identity(_ context.Context) (string, error) { return "test-machine", nil }

func (*fakePlex) LibrarySections(_ context.Context) ([]remap.Section, error) {
	return []remap.Section{{Key: "1", Title: textsafe.NewUntrusted("Movies"), Type: "movie"}}, nil
}

func (*fakePlex) LibraryAll(_ context.Context, _ string) ([]remap.LibItem, error) {
	return []remap.LibItem{{RatingKey: 1, Title: textsafe.NewUntrusted("Test"), Year: 2020, GUIDs: []string{"imdb://tt0001"}}}, nil
}

func (*fakePlex) ResolveEpisodeShow(_ context.Context, _ string) (string, error) { return "", nil }

type fakeTautulli struct{}

func (*fakeTautulli) Backup(_ context.Context) error { return nil }

func (*fakeTautulli) GetHistory(_ context.Context, _ url.Values) (*tautulli.HistoryPage, error) {
	return &tautulli.HistoryPage{Rows: nil, RecordsFiltered: 0}, nil
}

func (*fakeTautulli) UpdateMetadata(_ context.Context, _, _ string, _ remap.MediaType) error {
	return nil
}

func (*fakeTautulli) DeleteRecentlyAdded(_ context.Context) error {
	return nil
}

func TestNew(t *testing.T) {
	o := New(&fakePlex{}, &fakeTautulli{}, &config.Config{})
	if o == nil {
		t.Fatal("expected non-nil orchestrator")
	}
}

// TestRun_EmptyHistorySucceeds pins that a pass over a history with no rows
// has nothing to fix and has not failed.
func TestRun_EmptyHistorySucceeds(t *testing.T) {
	ft := &fakeTautulli{}
	o := New(&fakePlex{}, ft, &config.Config{DryRun: true})
	o.PaginationDelay = time.Millisecond
	o.RunLockPath = filepath.Join(t.TempDir(), "remap.lock")
	o.StatePath = filepath.Join(t.TempDir(), "state.json")
	ok := o.Run(t.Context())
	if !ok {
		t.Error("Run() = false, want true over an empty history (no entry to read is not a failure)")
	}
}

// --- Integration tests using httptest servers ---

func testServer(t *testing.T, handler http.HandlerFunc) *config.Config {
	t.Helper()
	srv := httptest.NewServer(withPlexIdentity(handler))
	t.Cleanup(srv.Close)
	return &config.Config{
		TautulliURL:    srv.URL,
		TautulliAPIKey: masked.NewSecret("test-key"),
		PlexURL:        srv.URL,
		PlexToken:      masked.NewSecret("test-token"),
		DryRun:         true,
	}
}

// withPlexIdentity answers the identity read every pass makes and hands every
// other request to h, so a case's handler describes only the calls it is
// about. A case that needs the identity read to fail serves it itself.
func withPlexIdentity(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Write([]byte(plexIdentity))
			return
		}
		h(w, r)
	}
}

func newOrch(t *testing.T, cfg *config.Config) *Orchestrator {
	t.Helper()
	pc, perr := plex.New(cfg.PlexURL, cfg.PlexToken, cfg.Proxy)
	if perr != nil {
		t.Fatalf("plex.New: %v", perr)
	}
	tc := tautulli.New(cfg.TautulliURL, cfg.TautulliAPIKey.Reveal(), &http.Client{})
	tc.RetryDelayUnit = time.Millisecond
	o := New(pc, tc, cfg)
	o.PaginationDelay = time.Millisecond
	o.RunLockPath = filepath.Join(t.TempDir(), "remap.lock")
	o.StatePath = filepath.Join(t.TempDir(), "state.json")
	return o
}

func TestCollectTautulliItems_SinglePage(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"response":{"result":"success","data":{
			"recordsFiltered":2,
			"data":[
				{"rating_key":42,"title":"Movie A","year":2020,"media_type":"movie","guid":"imdb://tt1111111"},
				{"rating_key":99,"grandparent_rating_key":50,"title":"Ep 1","grandparent_title":"Show B","year":2021,"media_type":"episode","guid":"tvdb://271557"}
			]
		}}}`))
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items == nil {
		t.Fatal("expected non-nil items")
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if items["42"].Title.Raw() != "Movie A" {
		t.Errorf("unexpected movie title: %s", items["42"].Title)
	}
	if items["50"].MediaType != remap.Show {
		t.Errorf("expected show, got %s", items["50"].MediaType)
	}
}

func TestCollectTautulliItems_CapturesEpisodeGUID(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"response":{"result":"success","data":{"recordsFiltered":1,"data":[{"rating_key":99,"grandparent_rating_key":50,"title":"Ep 1","grandparent_title":"Show B","year":2021,"media_type":"episode","guid":"plex://episode/5d9c081be98e47001eb0d74f"}]}}}`))
	})
	orch := newOrch(t, cfg)
	items, captured := orch.collectTautulliItems(t.Context())
	if items == nil {
		t.Fatal("expected non-nil items")
	}
	if captured != 1 {
		t.Errorf("episodeGUIDsCaptured = %d, want 1 (one plex://episode/ GUID retained for later show resolution)", captured)
	}
	guids := items["50"].EpisodeGUIDs
	if len(guids) != 1 || guids[0] != "plex://episode/5d9c081be98e47001eb0d74f" {
		t.Errorf("items[50].EpisodeGUIDs = %v, want [plex://episode/5d9c081be98e47001eb0d74f]", guids)
	}
}

func TestCollectTautulliItems_MultiPage(t *testing.T) {
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		start := r.URL.Query().Get("start")
		if start == "0" {
			w.Write([]byte(`{"response":{"result":"success","data":{
				"recordsFiltered":1500,
				"data":[{"rating_key":1,"title":"Movie 1","year":2020,"media_type":"movie","guid":""}]
			}}}`))
		} else {
			w.Write([]byte(`{"response":{"result":"success","data":{
				"recordsFiltered":1500,
				"data":[{"rating_key":2,"title":"Movie 2","year":2021,"media_type":"movie","guid":""}]
			}}}`))
		}
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items == nil {
		t.Fatal("expected non-nil items")
	}
	if len(items) != 2 {
		t.Errorf("expected 2 items, got %d", len(items))
	}
	if calls < 2 {
		t.Errorf("expected at least 2 API calls, got %d", calls)
	}
}

func TestCollectTautulliItems_APIError(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"response":{"result":"error","message":"bad request"}}`))
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items != nil {
		t.Errorf("expected nil on API error, got %v", items)
	}
}

func TestCollectTautulliItems_InvalidJSON(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`not json`))
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items != nil {
		t.Errorf("expected nil on invalid JSON, got %v", items)
	}
}

func TestCollectTautulliItems_EmptyData(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"response":{"result":"success","data":{"recordsFiltered":0,"data":[]}}}`))
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items == nil {
		t.Fatal("expected non-nil map")
	}
	if len(items) != 0 {
		t.Errorf("expected 0 items, got %d", len(items))
	}
}

func TestCollectTautulliItems_HTTPFailure(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items != nil {
		t.Errorf("expected nil on HTTP failure, got %v", items)
	}
}

func TestCollectTautulliItems_ExceedsMaxRecords(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"response":{"result":"success","data":{
			"recordsFiltered":500001,
			"data":[{"rating_key":1,"title":"M","year":2020,"media_type":"movie","guid":""}]
		}}}`))
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items != nil {
		t.Errorf("expected nil when records exceed cap, got %d items", len(items))
	}
}

func TestCollectTautulliItems_ExactPageBoundary(t *testing.T) {
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		start := r.URL.Query().Get("start")
		if start == "0" {
			w.Write([]byte(`{"response":{"result":"success","data":{
				"recordsFiltered":1000,
				"data":[{"rating_key":1,"title":"M","year":2020,"media_type":"movie","guid":""}]
			}}}`))
		} else {
			w.Write([]byte(`{"response":{"result":"success","data":{"recordsFiltered":1000,"data":[]}}}`))
		}
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items == nil {
		t.Fatal("expected non-nil items")
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 (start=1000 >= total=1000 should break)", calls)
	}
}

func TestCollectTautulliItems_PaginationIncrement(t *testing.T) {
	startValues := []string{}
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		startValues = append(startValues, r.URL.Query().Get("start"))
		start := r.URL.Query().Get("start")
		switch start {
		case "0", "1000":
			w.Write([]byte(`{"response":{"result":"success","data":{
				"recordsFiltered":2500,
				"data":[{"rating_key":1,"title":"M","year":2020,"media_type":"movie","guid":""}]
			}}}`))
		case "2000":
			w.Write([]byte(`{"response":{"result":"success","data":{
				"recordsFiltered":2500,
				"data":[{"rating_key":2,"title":"N","year":2021,"media_type":"movie","guid":""}]
			}}}`))
		default:
			w.Write([]byte(`{"response":{"result":"success","data":{"recordsFiltered":2500,"data":[]}}}`))
		}
	})
	orch := newOrch(t, cfg)
	items, _ := orch.collectTautulliItems(t.Context())
	if items == nil {
		t.Fatal("expected non-nil items")
	}
	if len(startValues) != 3 {
		t.Errorf("expected 3 API calls, got %d (starts: %v)", len(startValues), startValues)
	}
	want := []string{"0", "1000", "2000"}
	for i, s := range want {
		if i < len(startValues) && startValues[i] != s {
			t.Errorf("call %d: start = %q, want %q", i, startValues[i], s)
		}
	}
}

func TestCollectTautulliItems_CancelDuringPagination(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			defer cancel()
		}
		w.Write([]byte(`{"response":{"result":"success","data":{
			"recordsFiltered":5000,
			"data":[{"rating_key":1,"title":"M","year":2020,"media_type":"movie","guid":""}]
		}}}`))
	})
	orch := newOrch(t, cfg)
	orch.PaginationDelay = 200 * time.Millisecond
	items, _ := orch.collectTautulliItems(ctx)
	if items != nil {
		t.Errorf("expected nil on ctx cancel during pagination, got %d items", len(items))
	}
	if calls != 1 {
		t.Errorf("expected 1 API call before cancel, got %d", calls)
	}
}

// TestFindStaleKeys pins detection: a history key the library listed is not
// stale, and an unlisted movie or show key is.
func TestFindStaleKeys(t *testing.T) {
	items := map[string]remap.TautulliEntry{
		"42": {Title: textsafe.NewUntrusted("Listed"), MediaType: remap.Movie},
		"99": {Title: textsafe.NewUntrusted("Gone movie"), MediaType: remap.Movie},
		"10": {Title: textsafe.NewUntrusted("Gone show"), MediaType: remap.Show},
	}
	held := map[string]struct{}{"42": {}, "7": {}}
	stale := findStaleKeys(items, held)
	if _, ok := stale["42"]; ok {
		t.Error("stale holds 42, a key the library listed")
	}
	for _, key := range []string{"99", "10"} {
		if _, ok := stale[key]; !ok {
			t.Errorf("stale lacks %s, a key no library listed", key)
		}
	}
	if len(stale) != 2 {
		t.Errorf("stale = %v, want exactly 99 and 10", stale)
	}
}

func TestBuildPlexIndex_AllThreeIndexes(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/library/sections"):
			w.Write([]byte(`{"MediaContainer":{"Directory":[
				{"key":"1","title":"Movies","type":"movie"},
				{"key":"2","title":"TV Shows","type":"show"},
				{"key":"3","title":"Music","type":"artist"}
			]}}`))
		case strings.Contains(r.URL.Path, "/sections/1/all"):
			w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[
				{"title":"The Matrix","ratingKey":"42","year":1999,
				 "guid":"plex://movie/abc","Guid":[{"id":"imdb://tt0133093"}]}
			]}}`))
		case strings.Contains(r.URL.Path, "/sections/2/all"):
			w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[
				{"title":"Breaking Bad","ratingKey":"99","year":2008,
				 "guid":"plex://show/def","Guid":[{"id":"tvdb://81189"}]}
			]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	pc, perr := plex.New(cfg.PlexURL, cfg.PlexToken, cfg.Proxy)
	if perr != nil {
		t.Fatalf("plex.New: %v", perr)
	}
	idx, failed := remap.BuildPlexIndex(t.Context(), pc, 8)
	if failed != 0 {
		t.Errorf("failedSections = %d, want 0 (all scanned sections returned 200)", failed)
	}

	if _, ok := idx.ByGUID["imdb://tt0133093"]; !ok {
		t.Error("expected imdb GUID in idx.ByGUID")
	}
	if _, ok := idx.ByGUID["plex://movie/abc"]; !ok {
		t.Error("expected plex movie GUID in idx.ByGUID")
	}
	if _, ok := idx.ByGUID["tvdb://81189"]; !ok {
		t.Error("expected tvdb GUID in idx.ByGUID")
	}
	// These assertions omit remap's private key encoding; they only check
	// that both a movie and a show got indexed into all three maps.
	if !hasIndexedEntry(idx.ByTitleYear, "42", "1999", remap.Movie) {
		t.Error("expected the movie (The Matrix, 1999) in idx.ByTitleYear")
	}
	if !hasIndexedEntry(idx.ByTitleYear, "99", "2008", remap.Show) {
		t.Error("expected the show (Breaking Bad, 2008) in idx.ByTitleYear")
	}
	if !hasIndexedEntry(idx.ByTitle, "42", "1999", remap.Movie) {
		t.Error("expected the movie (The Matrix) in idx.ByTitle")
	}
	if !hasIndexedEntry(idx.ByTitle, "99", "2008", remap.Show) {
		t.Error("expected the show (Breaking Bad) in idx.ByTitle")
	}
}

// hasIndexedEntry reports whether an index map holds an entry for the given
// rating key, year and media type, without depending on remap's key encoding.
func hasIndexedEntry(index map[string]remap.PlexEntry, ratingKey, year string, mediaType remap.MediaType) bool {
	for _, e := range index {
		if e.RatingKey == ratingKey && e.Year == year && e.Type == mediaType {
			return true
		}
	}
	return false
}

func TestBuildPlexIndex_SkipsNonMovieShowSections(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/library/sections") {
			w.Write([]byte(`{"MediaContainer":{"Directory":[
				{"key":"3","title":"Music","type":"artist"}
			]}}`))
		} else {
			t.Error("should not fetch library items for non-movie/show sections")
			w.WriteHeader(http.StatusNotFound)
		}
	})
	pc, perr := plex.New(cfg.PlexURL, cfg.PlexToken, cfg.Proxy)
	if perr != nil {
		t.Fatalf("plex.New: %v", perr)
	}
	idx, failed := remap.BuildPlexIndex(t.Context(), pc, 8)
	if failed != 0 {
		t.Errorf("failedSections = %d, want 0 (non-movie/show sections are skipped, not failed)", failed)
	}
	if len(idx.ByGUID) != 0 || len(idx.ByTitleYear) != 0 || len(idx.ByTitle) != 0 {
		t.Error("expected empty indexes for music-only library")
	}
}

func TestBuildPlexIndex_CancelBetweenSections(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var sectionAllHits atomic.Int32
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/library/sections"):
			w.Write([]byte(`{"MediaContainer":{"Directory":[
				{"key":"1","title":"Movies","type":"movie"},
				{"key":"2","title":"TV","type":"show"}
			]}}`))
		case strings.Contains(r.URL.Path, "/sections/"):
			sectionAllHits.Add(1)
			cancel()
			w.Write([]byte(`{"MediaContainer":{"totalSize":0,"Metadata":[]}}`))
		}
	})
	pc, perr := plex.New(cfg.PlexURL, cfg.PlexToken, cfg.Proxy)
	if perr != nil {
		t.Fatalf("plex.New: %v", perr)
	}
	idx, _ := remap.BuildPlexIndex(ctx, pc, 1)
	if got := sectionAllHits.Load(); got != 1 {
		t.Errorf("expected 1 section fetch before cancel, got %d", got)
	}
	if !idx.Empty() {
		t.Errorf("expected empty indexes on early cancel")
	}
}

func TestApplyRemappings_DryRun(t *testing.T) {
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Write([]byte(`{}`))
	})
	cfg.DryRun = true
	orch := newOrch(t, cfg)
	matched := []remap.MatchResult{
		{Title: textsafe.NewUntrusted("Movie A"), Year: "2020", OldKey: "100", NewKey: "200", MediaType: remap.Movie, Method: remap.MethodGUID},
	}
	orch.applyRemappings(t.Context(), matched, nil)
	if calls != 0 {
		t.Errorf("expected 0 API calls in dry run, got %d", calls)
	}
}

// captureLogs installs a text handler at the default Info level over a buffer as the default logger for the
// test and returns that buffer. Tests using it must NOT be parallel (the
// default logger is process-global).
func captureLogs(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, nil)))
	return &buf
}

func TestApplyRemappings_DryRunPreviewLoggedAtInfo(t *testing.T) {
	buf := captureLogs(t)

	o := New(&fakePlex{}, &fakeTautulli{}, &config.Config{DryRun: true})
	matched := []remap.MatchResult{
		{Title: textsafe.NewUntrusted("Movie A"), Year: "2020", OldKey: "100", NewKey: "200", MediaType: remap.Movie, Method: remap.MethodGUID},
	}
	o.applyRemappings(t.Context(), matched, nil)

	out := buf.String()
	if !strings.Contains(out, "msg=remap") {
		t.Errorf("dry-run per-item preview must log at INFO so an operator previews changes at the default log level; got log:\n%s", out)
	}
	if !strings.Contains(out, "old_key=100") || !strings.Contains(out, "new_key=200") {
		t.Errorf("dry-run preview must name the would-be remap keys (old_key=100 new_key=200); got log:\n%s", out)
	}
	if !strings.Contains(out, "dry_run=true") {
		t.Errorf("dry-run preview must record dry_run=true; got log:\n%s", out)
	}
}

func TestApplyRemappings_LiveRemap(t *testing.T) {
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("cmd") != "update_metadata_details" {
			t.Errorf("unexpected cmd: %s", r.URL.Query().Get("cmd"))
		}
		w.Write([]byte(`{"response":{"result":"success"}}`))
	})
	cfg.DryRun = false
	orch := newOrch(t, cfg)
	matched := []remap.MatchResult{
		{Title: textsafe.NewUntrusted("Movie A"), Year: "2020", OldKey: "100", NewKey: "200", MediaType: remap.Movie, Method: remap.MethodGUID},
	}
	orch.applyRemappings(t.Context(), matched, nil)
	if calls != 1 {
		t.Errorf("expected 1 API call, got %d", calls)
	}
}

func TestApplyRemappings_APIError(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	cfg.DryRun = false
	orch := newOrch(t, cfg)
	matched := []remap.MatchResult{
		{Title: textsafe.NewUntrusted("Movie A"), Year: "2020", OldKey: "100", NewKey: "200", MediaType: remap.Movie, Method: remap.MethodGUID},
	}
	updated, failed, aborted := orch.applyRemappings(t.Context(), matched, nil)
	if updated != 0 {
		t.Errorf("updated = %d, want 0 (the only remap failed)", updated)
	}
	if failed != 1 {
		t.Errorf("failed = %d, want 1 (the single 500 response is one failed remap)", failed)
	}
	if aborted {
		t.Error("aborted = true, want false (a single failure must not trip the 10-failure breaker)")
	}
}

func TestApplyRemappings_EmptyMatched(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("should not call API with empty matched")
	})
	orch := newOrch(t, cfg)
	orch.applyRemappings(t.Context(), nil, nil)
}

func TestApplyRemappings_CancelledContext(t *testing.T) {
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Write([]byte(`{"response":{"result":"success"}}`))
	})
	cfg.DryRun = false
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	orch := newOrch(t, cfg)
	matched := []remap.MatchResult{
		{Title: textsafe.NewUntrusted("A"), OldKey: "1", NewKey: "2", MediaType: remap.Movie, Method: remap.MethodGUID},
		{Title: textsafe.NewUntrusted("B"), OldKey: "3", NewKey: "4", MediaType: remap.Movie, Method: remap.MethodGUID},
	}
	orch.applyRemappings(ctx, matched, nil)
	if calls > 1 {
		t.Errorf("expected at most 1 call with cancelled context, got %d", calls)
	}
}

func TestApplyRemappings_AbortsAfterConsecutiveFailures(t *testing.T) {
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	})
	cfg.DryRun = false
	orch := newOrch(t, cfg)
	matched := make([]remap.MatchResult, 15)
	for i := range matched {
		matched[i] = remap.MatchResult{
			Title: textsafe.NewUntrusted(fmt.Sprintf("Movie %d", i)), Year: "2020",
			OldKey: strconv.Itoa(i), NewKey: strconv.Itoa(100 + i),
			MediaType: remap.Movie, Method: remap.MethodGUID,
		}
	}
	updated, failed, aborted := orch.applyRemappings(t.Context(), matched, nil)
	if updated != 0 {
		t.Errorf("updated = %d, want 0", updated)
	}
	if calls > 10 {
		t.Errorf("calls = %d, want <= 10 (should abort after consecutive failures)", calls)
	}
	if failed != 10 {
		t.Errorf("failed = %d, want 10", failed)
	}
	if !aborted {
		t.Error("aborted = false, want true (breaker tripped after 10 consecutive failures)")
	}
}

func TestClearRecentlyAdded_DryRun(t *testing.T) {
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
	})
	cfg.DryRun = true
	orch := newOrch(t, cfg)
	if !orch.clearRecentlyAdded(t.Context()) {
		t.Error("clearRecentlyAdded() = false in dry run, want true (nothing to fail)")
	}
	if calls != 0 {
		t.Errorf("expected 0 API calls in dry run, got %d", calls)
	}
}

func TestClearRecentlyAdded_Live(t *testing.T) {
	calls := 0
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("cmd") != "delete_recently_added" {
			t.Errorf("unexpected cmd: %s", r.URL.Query().Get("cmd"))
		}
		w.Write([]byte(`{"response":{"result":"success"}}`))
	})
	cfg.DryRun = false
	orch := newOrch(t, cfg)
	if !orch.clearRecentlyAdded(t.Context()) {
		t.Error("clearRecentlyAdded() = false, want true on a successful clear")
	}
	if calls != 1 {
		t.Errorf("expected 1 API call, got %d", calls)
	}
}

func TestClearRecentlyAdded_HTTPError(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	cfg.DryRun = false
	orch := newOrch(t, cfg)
	if orch.clearRecentlyAdded(t.Context()) {
		t.Error("clearRecentlyAdded() = true, want false when the API call fails (incomplete cleanup must be reported)")
	}
}

// --- Run: detection and its guards, a whole pass against fakes ---

// Fixtures for whole passes. staleHistory is one watched movie whose old key,
// 100, no fixture library lists; heldHistory is one the movie listing holds.
const (
	staleHistory = `{"response":{"result":"success","data":{"recordsFiltered":1,"data":[
		{"rating_key":100,"title":"Stale Movie","year":2020,"media_type":"movie","guid":"imdb://tt1111111"}]}}}`
	heldHistory = `{"response":{"result":"success","data":{"recordsFiltered":1,"data":[
		{"rating_key":200,"title":"Stale Movie","year":2020,"media_type":"movie","guid":"imdb://tt1111111"}]}}}`
	moviesAndShowsList = `{"MediaContainer":{"Directory":[
		{"key":"1","title":"Movies","type":"movie"},{"key":"2","title":"TV Shows","type":"show"}]}}`
	showsOnlyList = `{"MediaContainer":{"Directory":[{"key":"2","title":"TV Shows","type":"show"}]}}`
	showListing   = `{"MediaContainer":{"totalSize":1,"size":1,"Metadata":[
		{"title":"Some Show","ratingKey":"400","year":2010,"guid":"plex://show/s","Guid":[{"id":"tvdb://4242"}]}]}}`
	emptyListing = `{"MediaContainer":{"totalSize":0,"size":0}}`
)

// movieListing is a section listing of n movies, n at least 1, the first of
// them the item staleHistory's movie now lives at (key 200, the same GUID).
func movieListing(n int) string {
	rows := []string{`{"title":"Stale Movie","ratingKey":"200","year":2020,"guid":"plex://movie/x","Guid":[{"id":"imdb://tt1111111"}]}`}
	for i := 1; i < n; i++ {
		rows = append(rows, fmt.Sprintf(`{"title":"Filler %d","ratingKey":"%d","year":2001,"Guid":[{"id":"imdb://tt%07d"}]}`,
			i, 300+i, 5000+i))
	}
	return fmt.Sprintf(`{"MediaContainer":{"totalSize":%d,"size":%d,"Metadata":[%s]}}`, n, n, strings.Join(rows, ","))
}

// passFake records what one pass sent: every Tautulli command in order, each
// metadata update's parameters, and the Plex by-key reads.
type passFake struct {
	cmds       []string
	updates    []url.Values
	byKeyReads int
	mu         sync.Mutex
}

// passServer serves a whole pass: history answers get_history, every other
// Tautulli command succeeds, sections is Plex's library list, and listings
// holds each section key's item listing.
func passServer(t *testing.T, history, sections string, listings map[string]string) (*passFake, *config.Config) {
	t.Helper()
	f := &passFake{}
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		cmd := r.URL.Query().Get("cmd")
		f.mu.Lock()
		if cmd != "" {
			f.cmds = append(f.cmds, cmd)
		}
		if cmd == "update_metadata_details" {
			f.updates = append(f.updates, r.URL.Query())
		}
		if strings.Contains(r.URL.Path, "/library/metadata/") {
			f.byKeyReads++
		}
		f.mu.Unlock()
		rest, underSections := strings.CutPrefix(r.URL.Path, "/library/sections/")
		section, isAll := strings.CutSuffix(rest, "/all")
		isListing := underSections && isAll
		switch {
		case cmd == "get_history":
			w.Write([]byte(history))
		case cmd != "":
			w.Write([]byte(`{"response":{"result":"success"}}`))
		case r.URL.Path == "/library/sections":
			w.Write([]byte(sections))
		case isListing && listings[section] != "":
			w.Write([]byte(listings[section]))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	cfg.DryRun = false
	return f, cfg
}

// assertNoTautulliWrite fails the test if the pass sent a backup or any write.
func (f *passFake) assertNoTautulliWrite(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, cmd := range []string{"backup_db", "update_metadata_details", "delete_recently_added"} {
		if slices.Contains(f.cmds, cmd) {
			t.Errorf("Tautulli commands = %v, want no %s from a refused pass", f.cmds, cmd)
		}
	}
}

// savedState writes a state file in the documented format and returns its
// path and bytes.
func savedState(t *testing.T, machineID, libraries string) (path string, data []byte) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "state.json")
	data = fmt.Appendf(nil, `{"machine_identifier":%q,"libraries":%s}`, machineID, libraries)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write state file: %v", err)
	}
	return path, data
}

// assertFileUnchanged fails the test if path no longer holds want.
func assertFileUnchanged(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("state file = %s, want it left as %s", got, want)
	}
}

// TestRun_RefusesAnotherServer pins the server pin: Plex answering with
// another machine identifier than the saved one stops the pass before step 1,
// so Tautulli hears nothing, and the log names both servers and the file to
// remove.
func TestRun_RefusesAnotherServer(t *testing.T) {
	buf := captureLogs(t)
	f, cfg := passServer(t, staleHistory, moviesSectionList, map[string]string{"1": movieListing(1)})
	orch := newOrch(t, cfg)
	path, before := savedState(t, "other-machine", `{"1":{"title":"Movies","items":1}}`)
	orch.StatePath = path

	if orch.Run(t.Context()) {
		t.Error("Run() = true, want false when Plex answered as another server")
	}
	f.mu.Lock()
	if len(f.cmds) != 0 {
		t.Errorf("Tautulli commands = %v, want none: the pin check precedes step 1", f.cmds)
	}
	f.mu.Unlock()
	out := buf.String()
	for _, want := range []string{"Plex answered as another server", "pinned=other-machine", "answered=test-machine", "state.json"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q; log:\n%s", want, out)
		}
	}
	assertFileUnchanged(t, path, before)
}

// TestRun_RefusesALibraryReadEmpty pins the empty case of the size guard: a
// library that lists no rows, recorded or not, or a recorded library gone from
// Plex's library list, stops the pass before any backup or write, logs why and
// what clears it, and records no count.
func TestRun_RefusesALibraryReadEmpty(t *testing.T) {
	const recorded = `{"1":{"title":"Movies","items":5},"2":{"title":"TV Shows","items":1}}`
	emptyLogs := []string{
		"Plex library lists no items", "library=Movies", "key=1",
		"a Plex movie or show library lists no items",
	}
	cases := []struct {
		name     string
		sections string
		listings map[string]string
		recorded string // "" for a first pass with no state file
		wantLogs []string
	}{
		{
			name: "a recorded library lists no rows", sections: moviesAndShowsList,
			listings: map[string]string{"1": emptyListing, "2": showListing},
			recorded: recorded, wantLogs: append([]string{"last_items=5"}, emptyLogs...),
		},
		{
			name: "a recorded library is gone from the list", sections: showsOnlyList,
			listings: map[string]string{"2": showListing}, recorded: recorded,
			wantLogs: []string{
				"Plex library shrank since the last pass", "library=Movies", "key=1", "last_items=5", "now_items=0",
				"a Plex library lists far fewer items than at the last pass", "state.json",
			},
		},
		{
			name: "a first pass meets a library that lists no rows", sections: moviesAndShowsList,
			listings: map[string]string{"1": emptyListing, "2": showListing}, wantLogs: emptyLogs,
		},
		{
			name: "the only library lists no rows", sections: moviesSectionList,
			listings: map[string]string{"1": emptyListing},
			recorded: `{"1":{"title":"Movies","items":5}}`, wantLogs: emptyLogs,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLogs(t)
			f, cfg := passServer(t, staleHistory, tc.sections, tc.listings)
			orch := newOrch(t, cfg)
			var before []byte
			if tc.recorded != "" {
				orch.StatePath, before = savedState(t, "test-machine", tc.recorded)
			}

			if orch.Run(t.Context()) {
				t.Error("Run() = true, want false when a library reads empty")
			}
			f.assertNoTautulliWrite(t)
			out := buf.String()
			for _, want := range tc.wantLogs {
				if !strings.Contains(out, want) {
					t.Errorf("log lacks %q; log:\n%s", want, out)
				}
			}
			if tc.recorded != "" {
				assertFileUnchanged(t, orch.StatePath, before)
				return
			}
			got, err := state.Load(t.Context(), orch.StatePath)
			if err != nil {
				t.Fatalf("state.Load: %v", err)
			}
			if got.MachineIdentifier != "test-machine" || len(got.Libraries) != 0 {
				t.Errorf("state = %+v, want the pin and no library count", got)
			}
		})
	}
}

// TestRun_EmptyHistoryPinsTheServer pins the pin on first contact: a pass
// with nothing in its history still records the server that answered, so a
// later pass that meets another server stops before step 1.
func TestRun_EmptyHistoryPinsTheServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first := New(&fakePlex{}, &fakeTautulli{}, &config.Config{DryRun: true})
	first.RunLockPath = filepath.Join(t.TempDir(), "remap.lock")
	first.StatePath = path

	if !first.Run(t.Context()) {
		t.Fatal("Run() = false, want true over an empty history")
	}
	got, err := state.Load(t.Context(), path)
	if err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if got.MachineIdentifier != "test-machine" {
		t.Fatalf("pinned machine_identifier = %q, want test-machine", got.MachineIdentifier)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}

	tc := &countingTautulli{}
	later := New(&otherServerPlex{}, tc, &config.Config{DryRun: true})
	later.RunLockPath = first.RunLockPath
	later.StatePath = path
	if later.Run(t.Context()) {
		t.Error("Run() = true, want false when another server answers after the pin")
	}
	if n := tc.calls.Load(); n != 0 {
		t.Errorf("Tautulli history reads = %d, want 0: the pin check precedes step 1", n)
	}
	assertFileUnchanged(t, path, before)
}

// otherServerPlex answers its identity read as another server than fakePlex.
type otherServerPlex struct{ fakePlex }

func (*otherServerPlex) Identity(_ context.Context) (string, error) { return "other-machine", nil }

// countingTautulli counts history reads.
type countingTautulli struct {
	fakeTautulli
	calls atomic.Int32
}

func (c *countingTautulli) GetHistory(ctx context.Context, params url.Values) (*tautulli.HistoryPage, error) {
	c.calls.Add(1)
	return c.fakeTautulli.GetHistory(ctx, params)
}

// TestRun_SecondReadListingTheKeyChangesNothing pins the second read before
// the first change: a key the first walk missed but the second lists is left
// alone, with no backup and no write.
func TestRun_SecondReadListingTheKeyChangesNothing(t *testing.T) {
	const withStaleKey = `{"MediaContainer":{"totalSize":2,"size":2,"Metadata":[
		{"title":"Stale Movie","ratingKey":"200","year":2020,"guid":"plex://movie/x","Guid":[{"id":"imdb://tt1111111"}]},
		{"title":"Stale Movie","ratingKey":"100","year":2020,"guid":"plex://movie/x","Guid":[{"id":"imdb://tt1111111"}]}]}}`
	var reads atomic.Int32
	var mu sync.Mutex
	var cmds []string
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		cmd := r.URL.Query().Get("cmd")
		switch {
		case cmd == "get_history":
			w.Write([]byte(staleHistory))
		case cmd != "":
			mu.Lock()
			cmds = append(cmds, cmd)
			mu.Unlock()
			w.Write([]byte(`{"response":{"result":"success"}}`))
		case r.URL.Path == "/library/sections":
			w.Write([]byte(moviesSectionList))
		case r.URL.Path == "/library/sections/1/all":
			if reads.Add(1) == 1 {
				w.Write([]byte(movieListing(1)))
				return
			}
			w.Write([]byte(withStaleKey))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	cfg.DryRun = false
	orch := newOrch(t, cfg)

	if !orch.Run(t.Context()) {
		t.Fatal("Run() = false, want true (a key Plex still lists is not a failure)")
	}
	if n := reads.Load(); n != 2 {
		t.Errorf("section reads = %d, want 2 (the walk and the read before the first change)", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(cmds) != 0 {
		t.Errorf("Tautulli commands = %v, want no backup or write for a key the second read lists", cmds)
	}
}

// TestRun_RefusesALibraryFarSmaller pins the shrink boundary the docs state:
// a library recorded at 10 items that now lists 4 stops the pass, and one
// that lists 5 passes the guard and is recorded at 5.
func TestRun_RefusesALibraryFarSmaller(t *testing.T) {
	const recorded = `{"1":{"title":"Movies","items":10}}`
	t.Run("10 to 4 stops", func(t *testing.T) {
		f, cfg := passServer(t, staleHistory, moviesSectionList, map[string]string{"1": movieListing(4)})
		orch := newOrch(t, cfg)
		path, before := savedState(t, "test-machine", recorded)
		orch.StatePath = path

		if orch.Run(t.Context()) {
			t.Error("Run() = true, want false when a library fell from 10 items to 4")
		}
		f.assertNoTautulliWrite(t)
		assertFileUnchanged(t, path, before)
	})
	t.Run("10 to 5 passes", func(t *testing.T) {
		f, cfg := passServer(t, staleHistory, moviesSectionList, map[string]string{"1": movieListing(5)})
		orch := newOrch(t, cfg)
		path, _ := savedState(t, "test-machine", recorded)
		orch.StatePath = path

		if !orch.Run(t.Context()) {
			t.Fatal("Run() = false, want true when a library fell from 10 items to 5")
		}
		f.mu.Lock()
		if !slices.Contains(f.cmds, "update_metadata_details") {
			t.Errorf("Tautulli commands = %v, want the stale key remapped", f.cmds)
		}
		f.mu.Unlock()
		got, err := state.Load(t.Context(), path)
		if err != nil {
			t.Fatalf("state.Load: %v", err)
		}
		if got.Libraries["1"].Items != 5 {
			t.Errorf("recorded items = %d, want 5 (the new baseline)", got.Libraries["1"].Items)
		}
	})
}

// TestRun_RemapsAStaleKeyEndToEnd pins a normal pass: a history key no library
// lists is matched by GUID to the item that holds it now, the backup comes
// before the write, the recently-added clear after it, and the state file
// records the server and the library. A first pass and a pinned one behave
// the same.
func TestRun_RemapsAStaleKeyEndToEnd(t *testing.T) {
	cases := []struct {
		name  string
		state func(t *testing.T) string
	}{
		{name: "first pass with no state file", state: func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "state.json")
		}},
		{name: "pass against the pinned server", state: func(t *testing.T) string {
			path, _ := savedState(t, "test-machine", `{"1":{"title":"Movies","items":1}}`)
			return path
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, cfg := passServer(t, staleHistory, moviesSectionList, map[string]string{"1": movieListing(1)})
			orch := newOrch(t, cfg)
			orch.StatePath = tc.state(t)

			if !orch.Run(t.Context()) {
				t.Fatal("Run() = false, want true (one stale key, matched and written)")
			}
			f.mu.Lock()
			wantCmds := []string{"get_history", "backup_db", "update_metadata_details", "delete_recently_added"}
			if !slices.Equal(f.cmds, wantCmds) {
				t.Errorf("Tautulli commands = %v, want %v", f.cmds, wantCmds)
			}
			if len(f.updates) != 1 {
				f.mu.Unlock()
				t.Fatalf("metadata updates = %d, want 1", len(f.updates))
			}
			u := f.updates[0]
			f.mu.Unlock()
			if u.Get("old_rating_key") != "100" || u.Get("new_rating_key") != "200" || u.Get("media_type") != "movie" {
				t.Errorf("update parameters = %v, want old_rating_key=100 new_rating_key=200 media_type=movie", u)
			}
			got, err := state.Load(t.Context(), orch.StatePath)
			if err != nil {
				t.Fatalf("state.Load: %v", err)
			}
			if got.MachineIdentifier != "test-machine" {
				t.Errorf("pinned machine_identifier = %q, want test-machine", got.MachineIdentifier)
			}
			want := map[string]state.Library{"1": {Title: "Movies", Items: 1}}
			if !maps.Equal(got.Libraries, want) {
				t.Errorf("recorded libraries = %v, want %v", got.Libraries, want)
			}
		})
	}
}

// TestRun_HeldKeyIsNotStale pins that a key the library lists is left alone,
// and that detection never asks Plex about a key by itself: a by-key answer
// cannot witness an absent item.
func TestRun_HeldKeyIsNotStale(t *testing.T) {
	f, cfg := passServer(t, heldHistory, moviesSectionList, map[string]string{"1": movieListing(1)})
	orch := newOrch(t, cfg)

	if !orch.Run(t.Context()) {
		t.Fatal("Run() = false, want true (nothing stale is not a failure)")
	}
	f.assertNoTautulliWrite(t)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byKeyReads != 0 {
		t.Errorf("by-key Plex reads = %d, want 0", f.byKeyReads)
	}
}

// TestRun_StateFileFaults pins the two state file faults: a file that does not
// decode fails the pass and is kept as the operator's evidence, and a file
// that cannot be saved fails the pass before any backup or write.
func TestRun_StateFileFaults(t *testing.T) {
	t.Run("a corrupt file is kept", func(t *testing.T) {
		buf := captureLogs(t)
		f, cfg := passServer(t, staleHistory, moviesSectionList, map[string]string{"1": movieListing(1)})
		orch := newOrch(t, cfg)
		path := filepath.Join(t.TempDir(), "state.json")
		corrupt := []byte(`{"machine_identifier":`)
		if err := os.WriteFile(path, corrupt, 0o600); err != nil {
			t.Fatalf("write state file: %v", err)
		}
		orch.StatePath = path

		if orch.Run(t.Context()) {
			t.Error("Run() = true, want false over a corrupt state file")
		}
		f.assertNoTautulliWrite(t)
		if out := buf.String(); !strings.Contains(out, "cannot read the state file") {
			t.Errorf("log lacks the read failure; log:\n%s", out)
		}
		assertFileUnchanged(t, path, corrupt)
	})
	t.Run("a file that cannot be saved", func(t *testing.T) {
		buf := captureLogs(t)
		f, cfg := passServer(t, staleHistory, moviesSectionList, map[string]string{"1": movieListing(1)})
		orch := newOrch(t, cfg)
		orch.StatePath = filepath.Join(t.TempDir(), "missing", "state.json")

		if orch.Run(t.Context()) {
			t.Error("Run() = true, want false when the state file cannot be saved")
		}
		f.assertNoTautulliWrite(t)
		if out := buf.String(); !strings.Contains(out, "cannot save the state file") {
			t.Errorf("log lacks the save failure; log:\n%s", out)
		}
	})
}

// TestRun_PlexIdentityFailureFailsThePass pins the identity read that opens
// every pass: the app refuses to start without a Plex token, so a pass that
// could not reach Plex fails and names Plex rather than reporting a clean
// verdict over a wrong address or a revoked token. A refused request and an
// answer that is not Plex's send an operator to the credential and the
// address; a server fault sends it to the server.
func TestRun_PlexIdentityFailureFailsThePass(t *testing.T) {
	cases := []struct {
		name    string
		respond http.HandlerFunc
		wantLog string
	}{
		{
			name:    "a refused token names the credential",
			respond: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
			wantLog: "Plex refused the identity read",
		},
		{
			name:    "an answer that is not Plex names the address",
			respond: func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) },
			wantLog: "Plex refused the identity read",
		},
		{
			name: "an HTML page at the address names the address",
			respond: func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte(`<!doctype html><title>Login</title>`))
			},
			wantLog: "Plex refused the identity read",
		},
		{
			name: "a redirect at the address names the address",
			respond: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
			},
			wantLog: "Plex refused the identity read",
		},
		{
			name:    "an identity naming no server names the address",
			respond: func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"MediaContainer":{}}`)) },
			wantLog: "Plex refused the identity read",
		},
		{
			name:    "a server fault reports Plex unreachable",
			respond: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotImplemented) },
			wantLog: "cannot reach Plex",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLogs(t)
			var mu sync.Mutex
			tautulliCalls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					tc.respond(w, r)
					return
				}
				mu.Lock()
				tautulliCalls++
				mu.Unlock()
				w.Write([]byte(`{"response":{"result":"success","data":{"recordsFiltered":0,"data":[]}}}`))
			}))
			t.Cleanup(srv.Close)
			orch := newOrch(t, &config.Config{
				TautulliURL:    srv.URL,
				TautulliAPIKey: masked.NewSecret("test-key"),
				PlexURL:        srv.URL,
				PlexToken:      masked.NewSecret("test-token"),
				DryRun:         true,
			})

			if orch.Run(t.Context()) {
				t.Error("Run() = true, want false when Plex did not answer its identity read")
			}
			out := buf.String()
			if !strings.Contains(out, tc.wantLog) {
				t.Errorf("log must carry %q so an operator is sent to the right place; log:\n%s", tc.wantLog, out)
			}
			mu.Lock()
			defer mu.Unlock()
			if tautulliCalls != 0 {
				t.Errorf("Tautulli calls = %d, want 0 (the identity read precedes step 1)", tautulliCalls)
			}
		})
	}
}

// --- remapStale: steps 3 to 6, driven by a stale set ---

// Plex fixtures for the remapStale tests: one movie library, holding either
// the item staleMovie matches by metadata ID or an unrelated one.
const (
	moviesSectionList = `{"MediaContainer":{"Directory":[{"key":"1","title":"Movies","type":"movie"}]}}`
	matchingMovieRow  = `{"MediaContainer":{"totalSize":1,"Metadata":[
		{"title":"Stale Movie","ratingKey":"200","year":2020,
		 "guid":"plex://movie/x","Guid":[{"id":"imdb://tt1111111"}]}
	]}}`
	otherMovieRow = `{"MediaContainer":{"totalSize":1,"Metadata":[
		{"title":"Entirely Different","ratingKey":"200","year":1999,
		 "guid":"plex://movie/y","Guid":[{"id":"imdb://tt9999999"}]}
	]}}`
)

// staleMovie is the stale set these tests hand to remapStale directly: a
// movie whose old key, 100, the fixture library does not list.
func staleMovie() map[string]remap.TautulliEntry {
	return map[string]remap.TautulliEntry{
		"100": {Title: textsafe.NewUntrusted("Stale Movie"), Year: "2020", MediaType: remap.Movie, GUID: "imdb://tt1111111"},
	}
}

// libraryIndex reads orch's Plex library as a pass does, for the tests that
// hand remapStale a stale set directly.
func libraryIndex(t *testing.T, orch *Orchestrator) remap.Index {
	t.Helper()
	idx, ok := orch.buildIndex(t.Context())
	if !ok {
		t.Fatal("buildIndex ok = false, want the fixture library read")
	}
	return idx
}

// remapStaleServer serves the given Plex section list and item listing, and
// hands every Tautulli command to cmds.
func remapStaleServer(t *testing.T, sections, items string, cmds http.HandlerFunc) *config.Config {
	t.Helper()
	return testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("cmd") != "":
			cmds(w, r)
		case strings.HasSuffix(r.URL.Path, "/library/sections"):
			w.Write([]byte(sections))
		case strings.Contains(r.URL.Path, "/sections/1/all"):
			w.Write([]byte(items))
		default:
			w.Write([]byte(`{}`))
		}
	})
}

// TestRemapStale_MatchedItemIsRemapped pins the write path and its order: a
// matched item is written to Tautulli, the backup precedes that first write
// because it is the only way back, and a pass whose updates all landed
// reports success.
func TestRemapStale_MatchedItemIsRemapped(t *testing.T) {
	var mu sync.Mutex
	var cmds []string
	cfg := remapStaleServer(t, moviesSectionList, matchingMovieRow, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cmds = append(cmds, r.URL.Query().Get("cmd"))
		mu.Unlock()
		w.Write([]byte(`{"response":{"result":"success"}}`))
	})
	cfg.DryRun = false
	orch := newOrch(t, cfg)
	stale := staleMovie()

	if !orch.remapStale(t.Context(), libraryIndex(t, orch), stale, len(stale)) {
		t.Fatal("remapStale() = false, want true (the one update landed and none failed)")
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(cmds, "update_metadata_details") {
		t.Errorf("cmds = %v, want update_metadata_details for the matched item", cmds)
	}
	if i := slices.Index(cmds, "backup_db"); i != 0 {
		t.Errorf("backup_db at index %d of %v, want 0: the recovery point must exist before the first write", i, cmds)
	}
}

// TestRemapStale_ShutdownDuringRemapReturnsFalse pins the post-apply guard: a
// shutdown interrupts an update without counting it as a failure, so a pass
// cancelled mid-remap would otherwise read as a clean one.
func TestRemapStale_ShutdownDuringRemapReturnsFalse(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	o := New(&fakePlex{}, &shutdownOnUpdateTautulli{cancel: cancel}, &config.Config{DryRun: false})
	stale := map[string]remap.TautulliEntry{
		"100": {Title: textsafe.NewUntrusted("Test"), Year: "2020", MediaType: remap.Movie, GUID: "imdb://tt0001"},
	}

	if o.remapStale(ctx, libraryIndex(t, o), stale, len(stale)) {
		t.Error("remapStale() = true, want false when a shutdown cancelled the pass during the remap phase")
	}
}

// TestRemapStale_BackupFailureAborts pins two contracts of the live backup.
// backup_db is sent once, because Tautulli writes another full copy for every
// request and nothing prunes them, and Tautulli's own error verdict means no
// backup was written. Either way the pass aborts before any write.
func TestRemapStale_BackupFailureAborts(t *testing.T) {
	cases := []struct {
		name   string
		backup func(w http.ResponseWriter, attempt int)
	}{
		{"server error is not retried", func(w http.ResponseWriter, attempt int) {
			if attempt == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte(`{"response":{"result":"success"}}`))
		}},
		{"error result counts as no backup", func(w http.ResponseWriter, _ int) {
			w.Write([]byte(`{"response":{"result":"error","message":"Failed to create backup."}}`))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			callCounts := map[string]int{}
			cfg := remapStaleServer(t, moviesSectionList, matchingMovieRow, func(w http.ResponseWriter, r *http.Request) {
				cmd := r.URL.Query().Get("cmd")
				mu.Lock()
				callCounts[cmd]++
				attempt := callCounts[cmd]
				mu.Unlock()
				if cmd == "backup_db" {
					tc.backup(w, attempt)
					return
				}
				w.Write([]byte(`{"response":{"result":"success"}}`))
			})
			cfg.DryRun = false
			orch := newOrch(t, cfg)
			stale := staleMovie()

			if orch.remapStale(t.Context(), libraryIndex(t, orch), stale, len(stale)) {
				t.Error("remapStale() = true, want false when backup_db failed in live mode (no recovery point)")
			}
			mu.Lock()
			defer mu.Unlock()
			if callCounts["backup_db"] != 1 {
				t.Errorf("backup_db sent %d times, want 1 (each request writes another backup file)", callCounts["backup_db"])
			}
			if callCounts["update_metadata_details"] != 0 {
				t.Errorf("update_metadata_details sent %d times after a failed backup, want 0", callCounts["update_metadata_details"])
			}
			if callCounts["delete_recently_added"] != 0 {
				t.Errorf("delete_recently_added sent %d times after a failed backup, want 0", callCounts["delete_recently_added"])
			}
		})
	}
}

// TestRemapStale_UnmatchedSkipsBackup pins the deferred backup: a stale item
// no method matched leaves nothing to write, so the pass spends no backup and
// still counts as a success.
func TestRemapStale_UnmatchedSkipsBackup(t *testing.T) {
	var mu sync.Mutex
	backupCalled := false
	cfg := remapStaleServer(t, moviesSectionList, otherMovieRow, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cmd") == "backup_db" {
			mu.Lock()
			backupCalled = true
			mu.Unlock()
		}
		w.Write([]byte(`{"response":{"result":"success"}}`))
	})
	cfg.DryRun = false
	cfg.FallbackTitleYear = true
	orch := newOrch(t, cfg)
	stale := staleMovie()

	if !orch.remapStale(t.Context(), libraryIndex(t, orch), stale, len(stale)) {
		t.Fatal("remapStale() = false, want true (an unmatched stale item is not a failure)")
	}
	mu.Lock()
	defer mu.Unlock()
	if backupCalled {
		t.Error("backup_db called with zero mappings ready; the gate must skip it")
	}
}

// staleMovies returns n stale movie entries and the Plex listing holding each
// one's current item, so a pass has n matches to write.
func staleMovies(n int) (map[string]remap.TautulliEntry, string) {
	const row = `{"title":"Stale Movie %d","ratingKey":"%d","year":2020,"Guid":[{"id":%q}]}`
	stale := make(map[string]remap.TautulliEntry, n)
	rows := make([]string, 0, n)
	for i := range n {
		guid := fmt.Sprintf("imdb://tt%07d", i+1)
		stale[strconv.Itoa(100+i)] = remap.TautulliEntry{
			Title:     textsafe.NewUntrusted(fmt.Sprintf("Stale Movie %d", i)),
			Year:      "2020",
			MediaType: remap.Movie,
			GUID:      guid,
		}
		rows = append(rows, fmt.Sprintf(row, i, 200+i, guid))
	}
	return stale, fmt.Sprintf(`{"MediaContainer":{"totalSize":%d,"Metadata":[%s]}}`, n, strings.Join(rows, ","))
}

// TestRemapStale_FailingPassReportsFailure pins the three tallies that fail a
// pass with stale items to work on: a recently-added clear that failed after
// an update landed, the consecutive-failure breaker tripping, and a pass
// whose only update failed.
func TestRemapStale_FailingPassReportsFailure(t *testing.T) {
	cases := []struct {
		name  string
		items int
		// ok decides one Tautulli command's answer by its attempt number;
		// false answers Tautulli's own error verdict.
		ok func(cmd string, attempt int) bool
	}{
		{
			name:  "the recently-added clear failed",
			items: 1,
			ok:    func(cmd string, _ int) bool { return cmd != "delete_recently_added" },
		},
		{
			name:  "the breaker tripped after an update landed",
			items: maxConsecutiveFailures + 1,
			ok: func(cmd string, attempt int) bool {
				return cmd != "update_metadata_details" || attempt == 1
			},
		},
		{
			name:  "the only update failed",
			items: 1,
			ok:    func(cmd string, _ int) bool { return cmd != "update_metadata_details" },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stale, listing := staleMovies(tc.items)
			var mu sync.Mutex
			attempts := map[string]int{}
			cfg := remapStaleServer(t, moviesSectionList, listing, func(w http.ResponseWriter, r *http.Request) {
				cmd := r.URL.Query().Get("cmd")
				mu.Lock()
				attempts[cmd]++
				attempt := attempts[cmd]
				mu.Unlock()
				if !tc.ok(cmd, attempt) {
					w.Write([]byte(`{"response":{"result":"error","message":"no"}}`))
					return
				}
				w.Write([]byte(`{"response":{"result":"success"}}`))
			})
			cfg.DryRun = false
			orch := newOrch(t, cfg)

			if orch.remapStale(t.Context(), libraryIndex(t, orch), stale, len(stale)) {
				t.Error("remapStale() = true, want false: this pass did not finish the work it started")
			}
		})
	}
}

// TestRemapStale_AmbiguousShowIsReportedUnmatched pins what the caller does
// with the library's refusal to name a show: with one episode GUID answering
// two shows, the stale show is reported unmatched and nothing is written,
// rather than matched by its title, which is the guess the refusal declined.
func TestRemapStale_AmbiguousShowIsReportedUnmatched(t *testing.T) {
	buf := captureLogs(t)
	var mu sync.Mutex
	var cmds []string
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("cmd") != "":
			mu.Lock()
			cmds = append(cmds, r.URL.Query().Get("cmd"))
			mu.Unlock()
			w.Write([]byte(`{"response":{"result":"success"}}`))
		case strings.HasSuffix(r.URL.Path, "/library/sections"):
			w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","title":"TV","type":"show"}]}}`))
		case strings.Contains(r.URL.Path, "/sections/1/all"):
			w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[
				{"title":"Stale Show","ratingKey":"300","year":2019,
				 "guid":"plex://show/new","Guid":[{"id":"tvdb://111"}]}
			]}}`))
		case r.URL.Path == "/library/all":
			w.Write([]byte(`{"MediaContainer":{"Metadata":[
				{"grandparentRatingKey":"300"},{"grandparentRatingKey":"301"}]}}`))
		default:
			w.Write([]byte(`{}`))
		}
	})
	cfg.DryRun = false
	cfg.FallbackTitleYear = true
	orch := newOrch(t, cfg)
	stale := map[string]remap.TautulliEntry{
		"10": {
			Title: textsafe.NewUntrusted("Stale Show"), Year: "2019", MediaType: remap.Show,
			GUID: "tvdb://999", EpisodeGUIDs: []string{"plex://episode/ambiguous"},
		},
	}

	if !orch.remapStale(t.Context(), libraryIndex(t, orch), stale, len(stale)) {
		t.Fatal("remapStale() = false, want true (a stale item left unmatched is not a failure)")
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(cmds, "update_metadata_details") {
		t.Errorf("cmds = %v, want no update_metadata_details: the show was matched by title after Plex refused to name it", cmds)
	}
	out := buf.String()
	if !strings.Contains(out, `msg="no match"`) || !strings.Contains(out, "key=10") {
		t.Errorf("the withheld show must be reported unmatched with its old key; log:\n%s", out)
	}
}

// TestRemapStale_ShowPlexStillHoldsIsLeftAlone pins what a self-resolution
// means: Plex's episode GUID search naming the stale key itself says Plex
// holds that show, so its same-title, same-year twin is never written in.
func TestRemapStale_ShowPlexStillHoldsIsLeftAlone(t *testing.T) {
	var mu sync.Mutex
	var cmds []string
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("cmd") != "":
			mu.Lock()
			cmds = append(cmds, r.URL.Query().Get("cmd"))
			mu.Unlock()
			w.Write([]byte(`{"response":{"result":"success"}}`))
		case strings.HasSuffix(r.URL.Path, "/library/sections"):
			w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","title":"TV 4K","type":"show"}]}}`))
		case strings.Contains(r.URL.Path, "/sections/1/all"):
			w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[
				{"title":"Twin Show","ratingKey":"41","year":2010,"guid":"plex://show/twin","Guid":[{"id":"tvdb://41"}]}
			]}}`))
		case r.URL.Path == "/library/all":
			w.Write([]byte(`{"MediaContainer":{"Metadata":[{"grandparentRatingKey":"40"}]}}`))
		default:
			w.Write([]byte(`{}`))
		}
	})
	cfg.DryRun = false
	cfg.FallbackTitleYear = true
	orch := newOrch(t, cfg)
	stale := map[string]remap.TautulliEntry{
		"40": {
			Title: textsafe.NewUntrusted("Twin Show"), Year: "2010", MediaType: remap.Show,
			EpisodeGUIDs: []string{"plex://episode/e1"},
		},
	}

	if !orch.remapStale(t.Context(), libraryIndex(t, orch), stale, len(stale)) {
		t.Fatal("remapStale() = false, want true (a show Plex holds is not a failure)")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(cmds) != 0 {
		t.Errorf("Tautulli commands = %v, want none: Plex still holds show 40", cmds)
	}
}

func TestRun_HistoryFailure(t *testing.T) {
	cfg := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	cfg.DryRun = true
	orch := newOrch(t, cfg)
	if orch.Run(t.Context()) {
		t.Error("expected false when history collection fails")
	}
}

func TestRun_DryRunSkipsBackup(t *testing.T) {
	backupCalled := false
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		cmd := r.URL.Query().Get("cmd")
		if cmd == "backup_db" {
			backupCalled = true
		}
		if cmd == "get_history" {
			w.Write([]byte(`{"response":{"result":"success","data":{"recordsFiltered":0,"data":[]}}}`))
			return
		}
		w.Write([]byte(`{}`))
	})
	cfg.DryRun = true
	orch := newOrch(t, cfg)
	orch.Run(t.Context())
	if backupCalled {
		t.Error("backup_db should not be called in dry run")
	}
}

// TestCreateBackup pins the recovery-point contract: a live pass asks
// Tautulli for exactly one backup, because every request writes another full
// copy that nothing prunes, and Tautulli's own error verdict means no backup
// was written, so the caller must not write either.
func TestCreateBackup(t *testing.T) {
	cases := []struct {
		name    string
		respond func(w http.ResponseWriter, attempt int)
		want    bool
	}{
		{name: "backup written", want: true, respond: func(w http.ResponseWriter, _ int) {
			w.Write([]byte(`{"response":{"result":"success"}}`))
		}},
		{name: "server error is not retried", respond: func(w http.ResponseWriter, attempt int) {
			if attempt == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte(`{"response":{"result":"success"}}`))
		}},
		{name: "error result counts as no backup", respond: func(w http.ResponseWriter, _ int) {
			w.Write([]byte(`{"response":{"result":"error","message":"Failed to create backup."}}`))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			attempts := 0
			cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				if cmd := r.URL.Query().Get("cmd"); cmd != "backup_db" {
					t.Errorf("unexpected cmd: %s", cmd)
					return
				}
				mu.Lock()
				attempts++
				attempt := attempts
				mu.Unlock()
				tc.respond(w, attempt)
			})
			cfg.DryRun = false
			orch := newOrch(t, cfg)
			if got := orch.createBackup(t.Context()); got != tc.want {
				t.Errorf("createBackup() = %v, want %v", got, tc.want)
			}
			mu.Lock()
			defer mu.Unlock()
			if attempts != 1 {
				t.Errorf("backup_db sent %d times, want 1 (each request writes another backup file)", attempts)
			}
		})
	}
	t.Run("dry run spends none", func(t *testing.T) {
		cfg := testServer(t, func(http.ResponseWriter, *http.Request) {
			t.Error("dry run reached Tautulli")
		})
		cfg.DryRun = true
		if !newOrch(t, cfg).createBackup(t.Context()) {
			t.Error("createBackup() = false in dry run, want true (nothing to fail)")
		}
	})
}

// TestRun_LiveNoWorkSkipsBackup pins the other half of the deferred-backup
// contract: a run with nothing stale never spends a backup.
func TestRun_LiveNoWorkSkipsBackup(t *testing.T) {
	backupCalled := false
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		cmd := r.URL.Query().Get("cmd")
		if cmd == "backup_db" {
			backupCalled = true
		}
		if cmd == "get_history" {
			w.Write([]byte(`{"response":{"result":"success","data":{"recordsFiltered":0,"data":[]}}}`))
			return
		}
		w.Write([]byte(`{}`))
	})
	cfg.DryRun = false
	orch := newOrch(t, cfg)
	if !orch.Run(t.Context()) {
		t.Fatal("Run() = false, want true when nothing is stale")
	}
	if backupCalled {
		t.Error("backup_db called on a live run with nothing to remap; backup is deferred until a mapping is ready")
	}
}

// TestReadLibrary_RefusesAnIncompleteLibrary pins both abort arms of the
// library read: a section that failed to load (the partial index could
// false-match a same-title twin from another section) and a library that
// indexed nothing.
func TestReadLibrary_RefusesAnIncompleteLibrary(t *testing.T) {
	pinned := state.State{MachineIdentifier: "test-machine"}
	t.Run("failed section", func(t *testing.T) {
		cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/library/sections"):
				w.Write([]byte(`{"MediaContainer":{"Directory":[
					{"key":"1","title":"Movies","type":"movie"},
					{"key":"2","title":"Movies 4K","type":"movie"}
				]}}`))
			case strings.Contains(r.URL.Path, "/sections/1/all"):
				w.Write([]byte(`{"MediaContainer":{"totalSize":1,"Metadata":[
					{"title":"Stale Movie","ratingKey":"200","year":2020,
					 "guid":"plex://movie/x","Guid":[{"id":"imdb://tt1111111"}]}
				]}}`))
			case strings.Contains(r.URL.Path, "/sections/2/all"):
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.Write([]byte(`{}`))
			}
		})
		orch := newOrch(t, cfg)
		if _, ok := orch.readLibrary(t.Context(), pinned); ok {
			t.Error("readLibrary ok = true, want false when a section fetch failed (a partial index must not be matched against)")
		}
	})
	t.Run("empty library", func(t *testing.T) {
		cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/library/sections") {
				w.Write([]byte(`{"MediaContainer":{"Directory":[]}}`))
				return
			}
			w.Write([]byte(`{}`))
		})
		orch := newOrch(t, cfg)
		if _, ok := orch.readLibrary(t.Context(), pinned); ok {
			t.Error("readLibrary ok = true, want false when nothing indexed")
		}
	})
}

// TestClearIfNeeded pins the recently-added clear policy: a live pass clears
// only once an update landed, because the clear empties Tautulli's whole
// recently-added list, and a failed clear reports failure so the next pass
// retries it.
func TestClearIfNeeded(t *testing.T) {
	cases := []struct {
		name      string
		dryRun    bool
		updated   int
		matched   int
		clearFail bool
		wantCalls int
		want      bool
	}{
		{name: "live update clears", updated: 1, matched: 1, wantCalls: 1, want: true},
		{name: "live pass without an update skips", matched: 1, want: true},
		{name: "live failed clear reports failure", updated: 1, matched: 1, clearFail: true, wantCalls: 1},
		{name: "dry run with a match sends nothing", dryRun: true, matched: 1, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				if cmd := r.URL.Query().Get("cmd"); cmd != "delete_recently_added" {
					t.Errorf("unexpected cmd: %s", cmd)
					return
				}
				calls++
				if tc.clearFail {
					w.Write([]byte(`{"response":{"result":"error","message":"no"}}`))
					return
				}
				w.Write([]byte(`{"response":{"result":"success"}}`))
			})
			cfg.DryRun = tc.dryRun
			orch := newOrch(t, cfg)
			if got := orch.clearIfNeeded(t.Context(), tc.updated, tc.matched); got != tc.want {
				t.Errorf("clearIfNeeded(updated=%d, matched=%d) = %v, want %v",
					tc.updated, tc.matched, got, tc.want)
			}
			if calls != tc.wantCalls {
				t.Errorf("delete_recently_added calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

// TestClearIfNeeded_DryRunPreviewsTheClear pins the other half of the policy:
// a dry run with a mapping ready previews the clear, so the preview never
// hides a mutation the live pass performs.
func TestClearIfNeeded_DryRunPreviewsTheClear(t *testing.T) {
	buf := captureLogs(t)

	cfg := testServer(t, func(http.ResponseWriter, *http.Request) {
		t.Error("dry run reached Tautulli")
	})
	cfg.DryRun = true
	if !newOrch(t, cfg).clearIfNeeded(t.Context(), 0, 1) {
		t.Fatal("clearIfNeeded() = false in dry run, want true")
	}
	out := buf.String()
	if !strings.Contains(out, "would clear recently added") {
		t.Errorf("dry run with a match must preview the recently-added clear; log:\n%s", out)
	}
	if strings.Contains(out, "skipping clear recently added") {
		t.Errorf("dry run with a match must not take the no-updates skip branch; log:\n%s", out)
	}
}

// TestRun_RefusesOverlappingRun pins the single-flight contract: a concurrent
// Run refuses immediately while another holds the lock, making no calls;
// once released, the next pass proceeds normally.
func TestRun_RefusesOverlappingRun(t *testing.T) {
	release := make(chan struct{})
	firstEntered := make(chan struct{})
	var histCalls atomic.Int32
	cfg := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cmd") == "get_history" {
			if histCalls.Add(1) == 1 {
				close(firstEntered)
				<-release
			}
			w.Write([]byte(`{"response":{"result":"success","data":{"recordsFiltered":0,"data":[]}}}`))
			return
		}
		w.Write([]byte(`{}`))
	})
	cfg.DryRun = true
	orch := newOrch(t, cfg)

	firstDone := make(chan bool)
	go func() { firstDone <- orch.Run(t.Context()) }()
	<-firstEntered // the first pass now holds the lock, blocked mid-collection

	if orch.Run(t.Context()) {
		t.Error("overlapping Run() = true, want false while another pass holds the lock")
	}
	if got := histCalls.Load(); got != 1 {
		t.Errorf("refused pass reached the API: get_history calls = %d, want 1 (only the holder's)", got)
	}

	close(release)
	if !<-firstDone {
		t.Error("holder Run() = false, want true (a refused contender must not affect the holder)")
	}

	// Lock released with the holder gone: the next pass proceeds normally.
	if !orch.Run(t.Context()) {
		t.Error("post-release Run() = false, want true (lock must be released after a pass)")
	}
	if got := histCalls.Load(); got != 2 {
		t.Errorf("get_history calls = %d, want 2 (holder + post-release pass)", got)
	}
}

// TestPassOutcome_succeeded pins the pass verdict: a partial remap still made
// progress and must not flap the health marker, while an aborted remap phase,
// a failed recently-added clear, or a pass whose every update failed is a
// failed pass.
func TestPassOutcome_succeeded(t *testing.T) {
	cases := []struct {
		name string
		out  passOutcome
		want bool
	}{
		{name: "nothing to remap", out: passOutcome{cleared: true}, want: true},
		{name: "every update landed", out: passOutcome{updated: 2, cleared: true}, want: true},
		{name: "one update landed beside one failure", out: passOutcome{updated: 1, failed: 1, cleared: true}, want: true},
		{name: "every update failed", out: passOutcome{failed: 2, cleared: true}},
		{name: "breaker tripped after an update landed", out: passOutcome{updated: 1, failed: 10, aborted: true, cleared: true}},
		{name: "clear failed after an update landed", out: passOutcome{updated: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.out.succeeded(); got != tc.want {
				t.Errorf("passOutcome%+v.succeeded() = %v, want %v", tc.out, got, tc.want)
			}
		})
	}
}

func TestPaginationDelay_DefaultWhenUnset(t *testing.T) {
	o := New(&fakePlex{}, &fakeTautulli{}, &config.Config{})
	if got := o.paginationDelay(); got != defaultPaginationDelay {
		t.Errorf("paginationDelay() = %v, want %v (default)", got, defaultPaginationDelay)
	}
}

// TestRun_CancelledContextReturnsFalse verifies a run cancelled mid-flight
// reports failure, not success, even if history collection itself succeeded.
func TestRun_CancelledContextReturnsFalse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o := New(&fakePlex{}, &fakeTautulli{}, &config.Config{DryRun: true})
	o.PaginationDelay = time.Millisecond
	o.RunLockPath = filepath.Join(t.TempDir(), "remap.lock")
	o.StatePath = filepath.Join(t.TempDir(), "state.json")
	if o.Run(ctx) {
		t.Error("Run() = true, want false when the context is cancelled (a shutdown-interrupted run must not report success)")
	}
}

// scriptedScheduler drives RunScheduler deterministically: each GetHistory
// call records when it came, takes passTime, and consumes the next failPlan
// entry, cancelling once the plan is exhausted so that pass is a
// shutdown-interrupted one and RunScheduler returns.
type scriptedScheduler struct {
	fakeTautulli
	failPlan []bool
	calls    []time.Time
	cancel   context.CancelFunc
	passTime time.Duration
}

func (f *scriptedScheduler) GetHistory(_ context.Context, _ url.Values) (*tautulli.HistoryPage, error) {
	i := len(f.calls)
	f.calls = append(f.calls, time.Now())
	time.Sleep(f.passTime)
	if i >= len(f.failPlan) {
		f.cancel()
		return nil, fmt.Errorf("scheduler stop after %d calls", i)
	}
	if f.failPlan[i] {
		return nil, fmt.Errorf("simulated tautulli failure on call %d", i)
	}
	return &tautulli.HistoryPage{}, nil
}

// runScripted runs RunScheduler at interval over failPlan, each pass taking
// passTime, until the plan is exhausted, and answers the scripted client and
// every verdict handed to setHealthy, in order. Call it inside a synctest
// bubble, whose clock jumps to each timer once the loop waits.
func runScripted(t *testing.T, interval, passTime time.Duration, failPlan []bool) (*scriptedScheduler, []bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ft := &scriptedScheduler{failPlan: failPlan, cancel: cancel, passTime: passTime}
	o := New(&fakePlex{}, ft, &config.Config{DryRun: true, RemapInterval: interval})
	o.RunLockPath = filepath.Join(t.TempDir(), "remap.lock")
	o.StatePath = filepath.Join(t.TempDir(), "state.json")
	var verdicts []bool
	o.RunScheduler(ctx, func(healthy bool) { verdicts = append(verdicts, healthy) })
	return ft, verdicts
}

// TestRunScheduler_PassAtStartThenOneIntervalAfterEach pins the schedule: the
// first pass at once, each next one interval after the previous one ends. A
// non-zero pass time is what tells that from a fixed grid counted from start.
func TestRunScheduler_PassAtStartThenOneIntervalAfterEach(t *testing.T) {
	buf := captureLogs(t)
	synctest.Test(t, func(t *testing.T) {
		const interval, passTime = time.Hour, 10 * time.Minute
		start := time.Now()
		ft, _ := runScripted(t, interval, passTime, []bool{false, false})
		if len(ft.calls) != 3 {
			t.Fatalf("RunScheduler ran %d passes, want 3; log:\n%s", len(ft.calls), buf.String())
		}
		for i, at := range ft.calls {
			if want := start.Add(time.Duration(i) * (interval + passTime)); !at.Equal(want) {
				t.Errorf("pass %d came %v after start, want %v", i, at.Sub(start), want.Sub(start))
			}
		}
		for _, at := range ft.calls[1:] {
			if want := "next_run_at=" + at.UTC().Format(time.RFC3339); !strings.Contains(buf.String(), want) {
				t.Errorf("log lacks %q, the next pass's real start; log:\n%s", want, buf.String())
			}
		}
	})
	if !strings.Contains(buf.String(), "mode=scheduled") {
		t.Errorf("expected the scheduled-mode shutdown line; log:\n%s", buf.String())
	}
}

// TestRunScheduler_ShutdownInterruptedRunNotCountedAsFailure verifies a
// scheduled run interrupted by shutdown is not logged as a failure, does not
// count toward the failure threshold, and does not flip the health marker.
func TestRunScheduler_ShutdownInterruptedRunNotCountedAsFailure(t *testing.T) {
	buf := captureLogs(t)
	synctest.Test(t, func(t *testing.T) {
		ft, verdicts := runScripted(t, time.Hour, 0, nil)
		if len(ft.calls) != 1 {
			t.Fatalf("RunScheduler ran %d passes, want 1", len(ft.calls))
		}
		if !slices.Equal(verdicts, []bool{true}) {
			t.Errorf("verdicts = %v, want [true] (the start verdict only)", verdicts)
		}
	})
	if out := buf.String(); strings.Contains(out, "run failed") {
		t.Errorf("shutdown-interrupted run logged a failure; want none. log:\n%s", out)
	}
}

// TestRunScheduler_FlipsUnhealthyAfterConsecutiveFailures pins the damping
// threshold: each failed pass counts toward it, the third in a row turns the
// verdict unhealthy, and the next good pass turns it healthy again.
func TestRunScheduler_FlipsUnhealthyAfterConsecutiveFailures(t *testing.T) {
	buf := captureLogs(t)
	synctest.Test(t, func(t *testing.T) {
		_, verdicts := runScripted(t, time.Hour, 0, []bool{true, true, true, false})
		if want := []bool{true, false, true}; !slices.Equal(verdicts, want) {
			t.Errorf("verdicts = %v, want %v (start, third failure, recovery); log:\n%s", verdicts, want, buf.String())
		}
	})
	out := buf.String()
	for _, want := range []string{"consecutive_failures=1", "consecutive_failures=2", "consecutive_failures=3", "retry_in=1h0m0s", "run complete"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q; log:\n%s", want, out)
		}
	}
}

// TestRunScheduler_ResetsFailureCountOnSuccess verifies a success between
// failures resets the count: fail, fail, succeed, fail never reaches 3.
func TestRunScheduler_ResetsFailureCountOnSuccess(t *testing.T) {
	buf := captureLogs(t)
	synctest.Test(t, func(t *testing.T) {
		_, verdicts := runScripted(t, time.Hour, 0, []bool{true, true, false, true})
		if slices.Contains(verdicts, false) {
			t.Errorf("verdicts = %v, want no unhealthy one; log:\n%s", verdicts, buf.String())
		}
	})
	if out := buf.String(); strings.Count(out, "consecutive_failures=1") != 2 {
		t.Errorf("want consecutive_failures=1 on the first failure and again after the success; log:\n%s", out)
	}
}

// shutdownOnUpdateTautulli cancels the run context on the first UpdateMetadata
// call and returns an error, simulating graceful shutdown arriving mid-remap.
type shutdownOnUpdateTautulli struct {
	fakeTautulli
	cancel context.CancelFunc
}

func (f *shutdownOnUpdateTautulli) UpdateMetadata(_ context.Context, _, _ string, _ remap.MediaType) error {
	f.cancel()
	return context.Canceled
}

func TestApplyRemappings_ShutdownDuringUpdateIsNotAFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	o := New(&fakePlex{}, &shutdownOnUpdateTautulli{cancel: cancel}, &config.Config{DryRun: false})
	matched := []remap.MatchResult{
		{Title: textsafe.NewUntrusted("A"), OldKey: "1", NewKey: "2", MediaType: remap.Movie, Method: remap.MethodGUID},
		{Title: textsafe.NewUntrusted("B"), OldKey: "3", NewKey: "4", MediaType: remap.Movie, Method: remap.MethodGUID},
	}
	updated, failed, aborted := o.applyRemappings(ctx, matched, nil)
	if updated != 0 {
		t.Errorf("updated = %d, want 0 (the update was interrupted by shutdown, not completed)", updated)
	}
	if failed != 0 {
		t.Errorf("failed = %d, want 0 (a shutdown-interrupted update is not a remap failure and must not count toward the consecutive-failure breaker)", failed)
	}
	if aborted {
		t.Error("aborted = true, want false (a shutdown breaks the loop cleanly; it does not trip the breaker)")
	}
}

// resolveFakePlex embeds fakePlex with a programmable ResolveEpisodeShow.
type resolveFakePlex struct {
	fakePlex
	resolve func(ctx context.Context, guid string) (string, error)
}

func (f *resolveFakePlex) ResolveEpisodeShow(ctx context.Context, guid string) (string, error) {
	return f.resolve(ctx, guid)
}

func TestResolveStaleShows(t *testing.T) {
	stale := map[string]remap.TautulliEntry{
		"10": {MediaType: remap.Show, EpisodeGUIDs: []string{"plex://episode/a"}},
		"20": {MediaType: remap.Movie, GUID: "imdb://tt1"},                        // movie: skipped
		"30": {MediaType: remap.Show},                                             // show, no episode GUIDs: skipped
		"40": {MediaType: remap.Show, EpisodeGUIDs: []string{"plex://episode/d"}}, // resolves to itself
	}
	fp := &resolveFakePlex{resolve: func(_ context.Context, guid string) (string, error) {
		switch guid {
		case "plex://episode/a":
			return "11", nil
		case "plex://episode/d":
			return "40", nil // same as the stale key: must be dropped
		default:
			return "", nil
		}
	}}
	o := New(fp, &fakeTautulli{}, &config.Config{})

	resolved, unresolved, present := o.resolveStaleShows(t.Context(), stale)
	if len(resolved) != 1 {
		t.Fatalf("resolved = %v, want exactly {10:11}", resolved)
	}
	if resolved["10"] != "11" {
		t.Errorf("resolved[10] = %q, want 11", resolved["10"])
	}
	if _, ok := resolved["40"]; ok {
		t.Error("a resolution to the same (unchanged) key must not be recorded")
	}
	if len(unresolved) != 0 {
		t.Errorf("unresolved = %v, want none (no lookup errored)", unresolved)
	}
	if !slices.Equal(present, []string{"40"}) {
		t.Errorf("present = %v, want [40]: Plex holds the show under its recorded key", present)
	}
}

// TestResolveStaleShows_ErroredResolutionIsReportedUnresolved pins the error
// arm: Plex refusing to name a show must reach the caller as a key to keep
// away from the title heuristics, not as a show that matched nothing.
func TestResolveStaleShows_ErroredResolutionIsReportedUnresolved(t *testing.T) {
	stale := map[string]remap.TautulliEntry{
		"10": {MediaType: remap.Show, EpisodeGUIDs: []string{"plex://episode/ambiguous"}},
		"20": {MediaType: remap.Show, EpisodeGUIDs: []string{"plex://episode/hit"}},
	}
	fp := &resolveFakePlex{resolve: func(_ context.Context, guid string) (string, error) {
		if guid == "plex://episode/hit" {
			return "21", nil
		}
		return "", fmt.Errorf("episode GUID matches items under more than one show")
	}}
	o := New(fp, &fakeTautulli{}, &config.Config{})

	resolved, unresolved, _ := o.resolveStaleShows(t.Context(), stale)
	if !slices.Equal(unresolved, []string{"10"}) {
		t.Errorf("unresolved = %v, want [10] (its only GUID errored)", unresolved)
	}
	if resolved["20"] != "21" {
		t.Errorf("resolved[20] = %q, want 21 (one show's error must not withhold another)", resolved["20"])
	}
}

// TestResolveStaleShows_ShutdownIsNotReportedAsAPlexRefusal pins the
// attribution: a lookup the pass cut off itself must not reach the caller as a
// show Plex would not name.
func TestResolveStaleShows_ShutdownIsNotReportedAsAPlexRefusal(t *testing.T) {
	stale := map[string]remap.TautulliEntry{
		"10": {MediaType: remap.Show, EpisodeGUIDs: []string{"plex://episode/a", "plex://episode/b"}},
	}
	tests := []struct {
		name   string
		answer func(ctx context.Context) (string, error)
	}{
		{
			name: "the shutdown landed during the request",
			answer: func(ctx context.Context) (string, error) {
				return "", fmt.Errorf("get /library/all: %w", ctx.Err())
			},
		},
		{
			name:   "the shutdown landed between two GUIDs",
			answer: func(context.Context) (string, error) { return "", nil },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fp := &resolveFakePlex{resolve: func(reqCtx context.Context, _ string) (string, error) {
				cancel()
				return tc.answer(reqCtx)
			}}
			o := New(fp, &fakeTautulli{}, &config.Config{})

			resolved, unresolved, _ := o.resolveStaleShows(ctx, stale)
			if len(unresolved) != 0 {
				t.Errorf("unresolved = %v, want none: the shutdown cut the lookup off, so Plex refused nothing", unresolved)
			}
			if len(resolved) != 0 {
				t.Errorf("resolved = %v, want none", resolved)
			}
		})
	}
}

func TestResolveOneShow_TriesUntilResolvedToleratingErrors(t *testing.T) {
	var calls int32
	fp := &resolveFakePlex{resolve: func(_ context.Context, guid string) (string, error) {
		atomic.AddInt32(&calls, 1)
		switch guid {
		case "plex://episode/err":
			return "", fmt.Errorf("transient boom") // error: logged, try next
		case "plex://episode/miss":
			return "", nil // no match: try next
		case "plex://episode/hit":
			return "500", nil
		}
		return "", nil
	}}
	o := New(fp, &fakeTautulli{}, &config.Config{})

	got, err := o.resolveOneShow(t.Context(),
		[]string{"plex://episode/err", "plex://episode/miss", "plex://episode/hit"})
	if err != nil {
		t.Fatalf("err = %v, want nil (a later GUID resolved, so no error decided the outcome)", err)
	}
	if got != "500" {
		t.Errorf("resolveOneShow = %q, want 500", got)
	}
	if calls != 3 {
		t.Errorf("resolve calls = %d, want 3 (each tried until the hit)", calls)
	}
}

// TestResolveOneShow_ReportsTheErrorWhenNothingResolved pins the error the
// caller acts on: with no GUID resolved, the first lookup error is returned
// rather than the empty key a GUID matching nothing produces.
func TestResolveOneShow_ReportsTheErrorWhenNothingResolved(t *testing.T) {
	fp := &resolveFakePlex{resolve: func(_ context.Context, guid string) (string, error) {
		if guid == "plex://episode/ambiguous" {
			return "", fmt.Errorf("two shows")
		}
		return "", nil
	}}
	o := New(fp, &fakeTautulli{}, &config.Config{})

	got, err := o.resolveOneShow(t.Context(),
		[]string{"plex://episode/ambiguous", "plex://episode/miss"})
	if err == nil {
		t.Fatal("err = nil, want the lookup error: Plex refusing to name the show is not the same answer as no show matching")
	}
	if got != "" {
		t.Errorf("resolveOneShow = %q, want empty", got)
	}
}

func TestCircuitBreaker_record(t *testing.T) {
	tests := []struct {
		name      string
		threshold int
		sequence  []bool
		wantTrip  []bool
	}{
		{
			name:      "trips exactly at the threshold of consecutive failures",
			threshold: 3,
			sequence:  []bool{false, false, false},
			wantTrip:  []bool{false, false, true},
		},
		{
			name:      "a success resets the consecutive count so a following failure run restarts from zero",
			threshold: 3,
			sequence:  []bool{false, false, true, false, false},
			wantTrip:  []bool{false, false, false, false, false},
		},
		{
			name:      "successes before any failure keep the breaker closed",
			threshold: 2,
			sequence:  []bool{true, true, true},
			wantTrip:  []bool{false, false, false},
		},
		{
			name:      "the breaker trips again after a reset once the threshold is reached anew",
			threshold: 2,
			sequence:  []bool{false, true, false, false},
			wantTrip:  []bool{false, false, false, true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cb := newCircuitBreaker(tc.threshold)
			for i, ok := range tc.sequence {
				if got := cb.record(ok); got != tc.wantTrip[i] {
					t.Errorf("step %d: record(%v) = %v, want %v", i, ok, got, tc.wantTrip[i])
				}
			}
		})
	}
}

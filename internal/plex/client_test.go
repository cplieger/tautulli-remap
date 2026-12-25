package plex

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/slogx/capture"
)

// The HTTP transport (retry, redirect refusal, status mapping, body caps)
// is github.com/cplieger/plexapi/v4 and is tested there. These tests pin the
// adapter: type mapping into remap structs, GUID normalization, and the
// workflow's fail-closed rules.

// newTestClient points the adapter at an httptest server.
func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, masked.NewSecret("test-token"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewRejectsBadURL(t *testing.T) {
	if _, err := New("not a url\x7f", masked.NewSecret("tok"), nil); err == nil {
		t.Error("New accepted a garbage URL")
	}
}

func TestLibrarySections(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/sections" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[
			{"key":"1","title":"Movies","type":"movie"},
			{"key":"2","title":"TV","type":"show"},
			{"key":"3","title":"Music","type":"artist"}]}}`))
	})
	got, err := c.LibrarySections(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Key != "1" || got[1].Type != "show" || got[2].Title.Raw() != "Music" {
		t.Errorf("LibrarySections = %+v", got)
	}
}

func TestLibrarySections_ErrorPropagates(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	if _, err := c.LibrarySections(t.Context()); err == nil {
		t.Error("nil error on 401 — a degraded Plex must not read as an empty library")
	}
}

// TestIdentity pins the adapter's split of a Plex identity failure: the
// answers that say the address or the token is wrong carry ErrConfig, and a
// server fault does not, because the two send an operator to different places.
func TestIdentity(t *testing.T) {
	t.Run("the machine identifier names the server that answered", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"abc123","friendlyName":"Home"}}`))
		})
		got, err := c.Identity(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got != "abc123" {
			t.Errorf("Identity = %q, want abc123", got)
		}
	})
	t.Run("a refused token is a configuration fault", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		_, err := c.Identity(t.Context())
		if !errors.Is(err, ErrConfig) {
			t.Errorf("err = %v, want ErrConfig: a 401 means the token is wrong, which no retry fixes", err)
		}
	})
	// Each of these is something answering at the configured address that is
	// not a Plex server: a wrong base URL, another web app or a proxy.
	notPlex := []struct {
		name    string
		respond http.HandlerFunc
	}{
		{"an answer carrying no Plex envelope", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}},
		{"an envelope naming no server", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"MediaContainer":{"friendlyName":"x"}}`))
		}},
		{"an HTML page", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<!doctype html><title>Login</title>`))
		}},
		{"JSON of the wrong shape", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":42}}`))
		}},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.example/login", http.StatusSeeOther)
		}},
		{"a body over the read cap", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"` + strings.Repeat("a", 10<<20) + `"}}`))
		}},
	}
	for _, tc := range notPlex {
		t.Run(tc.name+" is a configuration fault", func(t *testing.T) {
			c := newTestClient(t, tc.respond)
			got, err := c.Identity(t.Context())
			if !errors.Is(err, ErrConfig) {
				t.Errorf("err = %v, want ErrConfig: something answered PLEX_URL that is not Plex", err)
			}
			if got != "" {
				t.Errorf("Identity = %q beside its error, want empty", got)
			}
		})
	}
	t.Run("a server fault is not a configuration fault", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotImplemented)
		})
		_, err := c.Identity(t.Context())
		if err == nil {
			t.Fatal("nil error on 501")
		}
		if errors.Is(err, ErrConfig) {
			t.Errorf("err = %v, want no ErrConfig: a server fault is not a wrong address or token", err)
		}
	})
}

func TestLibraryAll(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/library/sections/7/all") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":4,"Metadata":[
			{"ratingKey":"100","title":"The Matrix","year":1999,
			 "guid":"com.plexapp.agents.imdb://tt0133093?lang=en",
			 "Guid":[{"id":"imdb://tt0133093"},{"id":"tmdb://603"}]},
			{"ratingKey":"tr-canary-key","title":"Broken"},
			{"ratingKey":"0102","title":"Leading zero"},
			{"ratingKey":"101","title":"NoGUIDs","year":2001}]}}`))
	})
	var logs bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&logs, nil)))
	got, err := c.LibraryAll(t.Context(), "7")
	if err != nil {
		t.Fatal(err)
	}
	// The non-canonical entries are skipped, never logged by key; the other two map through.
	if len(got) != 2 {
		t.Fatalf("LibraryAll = %d items, want 2 (invalid keys skipped): %+v", len(got), got)
	}
	out := logs.String()
	for _, want := range []string{"skipping a library item whose rating key is not canonical", "Broken", "Leading zero"} {
		if !strings.Contains(out, want) {
			t.Errorf("log = %q, want it to contain %q", out, want)
		}
	}
	if strings.Contains(out, "tr-canary-key") || strings.Contains(out, "0102") {
		t.Errorf("a skipped rating key reached the log: %q", out)
	}
	m := got[0]
	if m.RatingKey != 100 || m.Title.Raw() != "The Matrix" || m.Year != 1999 {
		t.Errorf("item = %+v", m)
	}
	// Legacy-agent GUID normalized + Guid array entries preserved.
	if len(m.GUIDs) != 3 {
		t.Errorf("GUIDs = %v, want 3 normalized entries", m.GUIDs)
	}
	for _, g := range m.GUIDs {
		if strings.Contains(g, "com.plexapp.agents") || strings.Contains(g, "?") {
			t.Errorf("unnormalized GUID leaked through: %q", g)
		}
	}
	if got[1].GUIDs != nil {
		t.Errorf("NoGUIDs item carries GUIDs: %v", got[1].GUIDs)
	}
}

func TestLibraryAll_NonNumericSectionKey(t *testing.T) {
	c := newTestClient(t, func(http.ResponseWriter, *http.Request) {
		t.Error("request reached the server for an invalid section key")
	})
	_, err := c.LibraryAll(t.Context(), "tr-canary-section")
	if err == nil {
		t.Fatal("nil error for non-numeric section key")
	}
	if strings.Contains(err.Error(), "tr-canary-section") {
		t.Errorf("error %q quotes the section key", err)
	}
}

func TestLibraryAll_ErrorPropagates(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if _, err := c.LibraryAll(t.Context(), "7"); err == nil {
		t.Error("nil error on 503 — a partial outage must not read as missing content")
	}
}

// TestLibraryAll_RepeatedPageIsAFailedRead pins the read of a server that
// answers every window with the rows of the first while counting more: paging
// cannot reach the rest of that listing, so the section fails rather than
// coming back as the one window it kept repeating.
func TestLibraryAll_RepeatedPageIsAFailedRead(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/library/sections/7/all") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":4,"Metadata":[
			{"ratingKey":"100","title":"The Matrix","year":1999},
			{"ratingKey":"101","title":"Barbie","year":2023}]}}`))
	})
	got, err := c.LibraryAll(t.Context(), "7")
	if err == nil {
		t.Fatalf("nil error for a listing paging cannot reach the end of; got %d items", len(got))
	}
	if len(got) != 0 {
		t.Errorf("LibraryAll = %d items beside its error, want 0: part of a listing must not read as the section", len(got))
	}
}

func TestResolveEpisodeShow(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    string
		wantErr bool
	}{
		{name: "unanimous grandparent resolves", want: "42", body: `{"MediaContainer":{"Metadata":[
			{"grandparentRatingKey":"42"},{"grandparentRatingKey":"42"}]}}`},
		{name: "disagreeing shows are an error", wantErr: true, body: `{"MediaContainer":{"Metadata":[
			{"grandparentRatingKey":"42"},{"grandparentRatingKey":"43"}]}}`},
		{name: "non-canonical show key is an error", wantErr: true, body: `{"MediaContainer":{"Metadata":[
			{"grandparentRatingKey":"42abc"}]}}`},
		{name: "a row carrying no show key resolves to nothing", want: "", body: `{"MediaContainer":{"Metadata":[
			{"title":"A movie row"}]}}`},
		{name: "no matches", want: "", body: `{"MediaContainer":{"Metadata":[]}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/library/all" || r.URL.Query().Get("guid") == "" {
					http.NotFound(w, r)
					return
				}
				_, _ = w.Write([]byte(tt.body))
			})
			got, err := c.ResolveEpisodeShow(t.Context(), "plex://episode/abc123")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("show = %q, want %q", got, tt.want)
			}
		})
	}
	t.Run("an empty guid is refused without a request", func(t *testing.T) {
		c := newTestClient(t, func(http.ResponseWriter, *http.Request) {
			t.Error("request sent for empty GUID")
		})
		got, err := c.ResolveEpisodeShow(t.Context(), "")
		if err == nil {
			t.Error("nil error for an empty GUID")
		}
		if got != "" {
			t.Errorf("show = %q, want empty", got)
		}
	})
	t.Run("error fails closed", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		if _, err := c.ResolveEpisodeShow(t.Context(), "plex://episode/x"); err == nil {
			t.Error("nil error on 401")
		}
	})
}

// TestNew_sendsThroughTheProxy pins that New hands its proxy to plexapi: the
// proxy answers for a host that does not resolve.
func TestNew_sendsThroughTheProxy(t *testing.T) {
	var seen string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.Host
		_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"via-proxy"}}`))
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	c, err := New("http://plex.invalid:32400", masked.NewSecret("tok"), http.ProxyURL(proxyURL))
	if err != nil {
		t.Fatal(err)
	}
	id, err := c.Identity(t.Context())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	if id != "via-proxy" || seen != "plex.invalid:32400" {
		t.Errorf("Identity = %q, proxy saw host %q; want via-proxy from plex.invalid:32400", id, seen)
	}
}

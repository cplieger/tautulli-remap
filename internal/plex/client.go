// Package plex adapts the shared github.com/cplieger/plexapi/v4 client to the
// remap workflow's types. The library owns the requests: the token in a
// header, redirects, retries and bounded reads. This package owns the
// http.Client that carries them, the mapping into remap.Section /
// remap.LibItem, the GUID normalization, and the workflow's fail-closed rules.
package plex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/outbound/httpclient"
	"github.com/cplieger/go/outbound/rest"
	"github.com/cplieger/go/textsafe/v2"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/tautulli-remap/internal/remap"
)

// ErrConfig wraps an answer no retry can fix and no server fault explains: a
// refused or missing token, a path the server will not serve, a redirect, or
// an answer that is not Plex's (no envelope, a body that is not Plex's JSON,
// an over-cap body, an identity naming no server), which is what a wrong base
// URL or a non-Plex origin returns. A caller reports the configured address
// and credential rather than a server fault.
var ErrConfig = errors.New("plex refused the request or did not answer as Plex")

// requestTimeout bounds one try of a request, its answer included, and
// answerTimeout the wait for Plex to begin that answer.
const (
	requestTimeout = 2 * time.Minute
	answerTimeout  = 15 * time.Second
	// rateLimitWait is the longest wait before a request Plex answered with 429
	// is sent again.
	rateLimitWait = 5 * time.Second
)

// Client is the remap-facing Plex API client.
type Client struct {
	api *plexapi.Client
}

// New builds the client for the given server URL and token, which the library
// validates. It sends through proxy; a nil proxy dials direct.
func New(plexURL string, token masked.Secret, proxy func(*http.Request) (*url.URL, error)) (*Client, error) {
	transport := httpclient.Transport(httpclient.WithProxy(proxy), httpclient.WithHeaderTimeout(answerTimeout))
	api, err := plexapi.New(plexURL, token, &http.Client{Transport: transport, Timeout: requestTimeout},
		httpclient.WithRateLimitRetry(rateLimitWait),
		httpclient.WithExhaustedLevel(slog.LevelDebug)) // the orchestrator logs a failed read
	if err != nil {
		return nil, fmt.Errorf("plex client: %w", err)
	}
	if api.Unencrypted() {
		slog.Warn(rest.InTheClear, "service", "plex")
	}
	return &Client{api: api}, nil
}

// LibrarySections returns all library sections. A non-nil error means the
// list could not be fetched; callers treat that as a degraded Plex rather
// than an empty library.
func (c *Client) LibrarySections(ctx context.Context) ([]remap.Section, error) {
	sections, err := c.api.Sections(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch Plex sections: %w", err)
	}
	out := make([]remap.Section, 0, len(sections))
	for _, s := range sections {
		out = append(out, remap.Section{Key: s.Key, Title: textsafe.NewUntrusted(s.Title), Type: s.Type})
	}
	return out, nil
}

// LibraryAll returns all items in the identified section, with rating keys
// parsed and GUIDs normalized (unsupported formats dropped, entries whose
// rating key is not canonical skipped with a warning that omits the key).
// plexapi refuses a non-canonical section key with an error that omits it. A
// non-nil error means the section could not be fetched; callers must not
// mistake a partial outage for missing content. An empty slice with a nil error is no evidence that
// the section is empty either: a section whose storage is unmounted lists no
// rows with a 200, exactly as a genuinely empty one does.
func (c *Client) LibraryAll(ctx context.Context, sectionKey string) ([]remap.LibItem, error) {
	items, err := c.api.SectionItems(ctx, plexapi.RatingKey(sectionKey))
	if err != nil {
		return nil, fmt.Errorf("fetch Plex library items: %w", err)
	}
	out := make([]remap.LibItem, 0, len(items))
	for i := range items {
		m := &items[i]
		rk, err := strconv.Atoi(m.RatingKey)
		if err != nil || plexapi.RatingKey(m.RatingKey).Validate() != nil {
			slog.Warn("skipping a library item whose rating key is not canonical", "title", textsafe.Sanitize(m.Title))
			continue
		}
		var guids []string
		if g := remap.NormalizeGUID(m.GUID); g != "" {
			guids = append(guids, g)
		}
		for _, g := range m.GUIDs {
			if ng := remap.NormalizeGUID(g.ID); ng != "" {
				guids = append(guids, ng)
			}
		}
		out = append(out, remap.LibItem{
			RatingKey: rk, Title: textsafe.NewUntrusted(m.Title), Year: m.Year, GUIDs: guids,
		})
	}
	return out, nil
}

// Identity returns the machine identifier of the Plex server that answered,
// the one read whose answer names the server rather than describing content.
// The answers ErrConfig lists wrap it; any other non-nil error is a transport
// failure, a status still transient after retries, or a 5xx server fault.
func (c *Client) Identity(ctx context.Context) (string, error) {
	id, err := c.api.Identity(ctx)
	if err != nil {
		if isConfigAnswer(err) {
			return "", fmt.Errorf("%w: %w", ErrConfig, err)
		}
		return "", fmt.Errorf("plex identity: %w", err)
	}
	return id.MachineIdentifier, nil
}

// isConfigAnswer reports whether err is an answer from the configured address
// that ErrConfig describes: a non-transient status below 500, a redirect away
// from it, an answer no Plex server sends, or one over the read cap.
func isConfigAnswer(err error) bool {
	if se, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return se.Code < 500 && !se.IsTransient()
	}
	_, redirected := errors.AsType[*httpclient.RedirectRefusedError](err)
	_, notPlex := errors.AsType[*rest.AnswerError](err)
	return redirected || notPlex || httpclient.CauseOf(err) == httpclient.CauseTooLarge
}

// ResolveEpisodeShow resolves a Plex episode GUID (plex://episode/<hash>)
// to the rating key of the show that currently contains it. Returns ("", nil)
// when the GUID matched nothing, or matched only rows carrying no show key.
// An empty GUID, matches disagreeing on their show, a show key that is not
// a canonical rating key, and a lookup that could not be completed are errors.
func (c *Client) ResolveEpisodeShow(ctx context.Context, episodeGUID string) (string, error) {
	show, err := c.api.ShowForEpisodeGUID(ctx, episodeGUID)
	if err != nil {
		return "", fmt.Errorf("plex guid resolve: %w", err)
	}
	return show, nil
}

// Package plex adapts the shared github.com/cplieger/plexapi/v4 client to the
// remap workflow's types. The HTTP transport — token-in-header-only,
// redirect refusal, same-origin path guard, transparent retry of transient
// failures, bounded reads — is the library's; this package owns only the
// mapping into remap.Section / remap.LibItem, the GUID normalization, and
// the workflow's fail-closed rules.
package plex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"

	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/textsafe"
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

// Client is the remap-facing Plex API client.
type Client struct {
	api *plexapi.Client
}

// New builds the client for the given server URL and token. The library
// validates the URL and installs the hardened transport (refuse-all
// redirects, header-borne token, retry with Retry-After honoring), which
// sends through proxy; a nil proxy dials direct.
func New(plexURL string, token masked.Secret, proxy func(*http.Request) (*url.URL, error)) (*Client, error) {
	api, err := plexapi.New(plexURL, token, plexapi.WithProxy(proxy))
	if err != nil {
		return nil, fmt.Errorf("plex client: %w", err)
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
	// plexapi refuses only an envelope-less answer; an envelope without the
	// field still decodes, and an empty ID would name no server.
	if id.MachineIdentifier == "" {
		return "", fmt.Errorf("%w: plex identity: the answer names no server", ErrConfig)
	}
	return id.MachineIdentifier, nil
}

// isConfigAnswer reports whether err is an answer from the configured address
// that ErrConfig describes: a non-transient status below 500 (a 3xx redirect
// plexapi refuses to follow, a 4xx), an answer plexapi could not classify, a
// body that does not decode as the identity, or one over the read cap.
func isConfigAnswer(err error) bool {
	if se, ok := errors.AsType[*plexapi.StatusError](err); ok {
		return se.Code < 500 && !se.IsTransient()
	}
	_, tooLarge := errors.AsType[*plexapi.ResponseTooLargeError](err)
	_, syntax := errors.AsType[*json.SyntaxError](err)
	_, wrongType := errors.AsType[*json.UnmarshalTypeError](err)
	return plexapi.IsUnknownAnswer(err) || tooLarge || syntax || wrongType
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

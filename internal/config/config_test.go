package config

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/slogx/capture"
)

// TestMain clears the proxy settings and the secrets' file settings, so a
// proxy or a secret file in the shell running the tests cannot make Load
// refuse, or read another secret, in a test that sets none.
func TestMain(m *testing.M) {
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "TAUTULLI_API_KEY_FILE", "PLEX_TOKEN_FILE"} {
		_ = os.Unsetenv(key)
	}
	os.Exit(m.Run())
}

func TestLoad(t *testing.T) {
	t.Setenv("TAUTULLI_URL", "http://localhost:8181")
	t.Setenv("TAUTULLI_API_KEY", "test-key")
	t.Setenv("PLEX_URL", "http://localhost:32400")
	t.Setenv("PLEX_TOKEN", "test-token")
	t.Setenv("DRY_RUN", "false")
	t.Setenv("FALLBACK_TITLE_YEAR", "true")
	t.Setenv("FALLBACK_TITLE_ONLY", "true")
	t.Setenv("REMAP_INTERVAL", "12h")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.TautulliURL != "http://localhost:8181" {
		t.Errorf("TautulliURL = %q", cfg.TautulliURL)
	}
	if cfg.DryRun {
		t.Error("DryRun should be false")
	}
	if !cfg.FallbackTitleYear {
		t.Error("FallbackTitleYear should be true")
	}
	if !cfg.FallbackTitleOnly {
		t.Error("FallbackTitleOnly should be true")
	}
	if cfg.RemapInterval != 12*time.Hour {
		t.Errorf("RemapInterval = %v, want 12h", cfg.RemapInterval)
	}
	if cfg.TautulliAPIKey.Reveal() != "test-key" {
		t.Errorf("TautulliAPIKey = %q, want %q", cfg.TautulliAPIKey.Reveal(), "test-key")
	}
	if cfg.PlexURL != "http://localhost:32400" {
		t.Errorf("PlexURL = %q, want %q", cfg.PlexURL, "http://localhost:32400")
	}
	if cfg.PlexToken.Reveal() != "test-token" {
		t.Errorf("PlexToken = %q, want %q", cfg.PlexToken.Reveal(), "test-token")
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("TAUTULLI_API_KEY", "key")
	t.Setenv("PLEX_TOKEN", "token")
	t.Setenv("DRY_RUN", "")
	t.Setenv("REMAP_INTERVAL", "")
	t.Setenv("FALLBACK_TITLE_YEAR", "")
	t.Setenv("FALLBACK_TITLE_ONLY", "")
	t.Setenv("TAUTULLI_URL", "")
	t.Setenv("PLEX_URL", "")
	t.Setenv("MAX_HISTORY_RECORDS", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.TautulliURL != "http://tautulli:8181" {
		t.Errorf("TautulliURL = %q, want default", cfg.TautulliURL)
	}
	if cfg.PlexURL != "http://plex:32400" {
		t.Errorf("PlexURL = %q, want default", cfg.PlexURL)
	}
	if !cfg.DryRun {
		t.Error("DryRun should default to true")
	}
	if !cfg.FallbackTitleYear {
		t.Error("FallbackTitleYear should default to true")
	}
	if cfg.FallbackTitleOnly {
		t.Error("FallbackTitleOnly should default to false")
	}
	if cfg.MaxHistoryRecords != DefaultMaxHistoryRecords {
		t.Errorf("MaxHistoryRecords = %d, want %d (the default)", cfg.MaxHistoryRecords, DefaultMaxHistoryRecords)
	}
}

// TestLoad_MissingRequiredEnv pins the only absence envx reports for a
// required secret: its plain variable and its _FILE setting both unset is a
// *envx.MissingError naming the plain variable. An empty value is not
// absence; TestLoad_refusesASecretWithNoVisibleCharacter covers it.
func TestLoad_MissingRequiredEnv(t *testing.T) {
	tests := []struct {
		name    string
		wantKey envx.Key
		other   string
	}{
		{"missing api key", envx.K("TAUTULLI_API_KEY"), "PLEX_TOKEN"},
		{"missing plex token", envx.K("PLEX_TOKEN"), "TAUTULLI_API_KEY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetEnv(t, tt.wantKey.String())
			t.Setenv(tt.other, "set")

			_, err := Load()
			var merr *envx.MissingError
			ok := errors.As(err, &merr)
			if !ok {
				t.Fatalf("Load() error = %v (%T), want *envx.MissingError", err, err)
			}
			if merr.Key != tt.wantKey {
				t.Errorf("MissingError.Key = %q, want %q", merr.Key.String(), tt.wantKey.String())
			}
			if !strings.Contains(err.Error(), tt.wantKey.String()) {
				t.Errorf("error message %q does not mention %q", err.Error(), tt.wantKey.String())
			}
		})
	}
}

func TestLoadInvalidRemapInterval(t *testing.T) {
	t.Setenv("TAUTULLI_API_KEY", "key")
	t.Setenv("PLEX_TOKEN", "token")
	t.Setenv("REMAP_INTERVAL", "notaduration")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.RemapInterval != 0 {
		t.Errorf("RemapInterval = %v, want 0", cfg.RemapInterval)
	}
}

// captureLogs redirects the default slog logger into a buffer for the test and
// returns a closure yielding its contents. parseRemapInterval warns through the
// package default logger, so this lets a test assert on those side-effects.
func captureLogs(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return buf.String
}

// TestParseRemapInterval covers the values parseRemapInterval accepts
// silently: the sentinels that select resident-idle mode (0), parseable
// positive durations that pass through unchanged, and parseable zero-valued
// durations. None of these may emit a REMAP_INTERVAL warning. Asserting the
// absence of a warning is what pins the sentinel switch: drop "off" from it and
// "off" falls through to time.ParseDuration, which fails and warns.
func TestParseRemapInterval(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{"empty is resident-idle", "", 0},
		{"off sentinel", "off", 0},
		{"disabled sentinel", "disabled", 0},
		{"zero sentinel", "0", 0},
		{"zero-seconds sentinel", "0s", 0},
		{"uppercase OFF with surrounding spaces", "  OFF  ", 0},
		{"mixed-case Disabled", "Disabled", 0},
		{"whitespace only normalizes to empty", "   ", 0},
		{"positive duration passes through", "24h", 24 * time.Hour},
		{"compound duration passes through", "6h30m", 6*time.Hour + 30*time.Minute},
		{"surrounding spaces on a duration parse", " 24h ", 24 * time.Hour},
		{"parseable zero hours accepted silently", "0h", 0},
		{"parseable zero ms accepted silently", "0ms", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getLogs := captureLogs(t)
			got := parseRemapInterval(tt.raw)
			if got != tt.want {
				t.Errorf("parseRemapInterval(%q) = %v, want %v", tt.raw, got, tt.want)
			}
			if logs := getLogs(); strings.Contains(logs, "REMAP_INTERVAL") {
				t.Errorf("parseRemapInterval(%q) emitted an unexpected warning: %q", tt.raw, logs)
			}
		})
	}
}

// TestParseRemapInterval_rejectsInvalid covers the values parseRemapInterval
// rejects: unparseable input and negative durations both default to off (0) and
// must warn. The negative case is the boundary partner of the silent "0h" case
// above: it pins `d < 0` against a `d <= 0` mutation, which would wrongly warn
// on and reject a zero-valued duration. The specific warning phrase
// distinguishes the two rejection reasons. No warning may echo the value.
func TestParseRemapInterval_rejectsInvalid(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		wantWarning string
	}{
		{"unparseable value", "notaduration", "invalid REMAP_INTERVAL"},
		{"value from a secret expansion", "tr-canary", "invalid REMAP_INTERVAL"},
		{"garbage with digits", "12parsecs", "invalid REMAP_INTERVAL"},
		{"negative hours", "-5h", "negative REMAP_INTERVAL"},
		{"negative compound", "-1h30m", "negative REMAP_INTERVAL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getLogs := captureLogs(t)
			got := parseRemapInterval(tt.raw)
			if got != 0 {
				t.Errorf("parseRemapInterval(%q) = %v, want 0 (off)", tt.raw, got)
			}
			logs := getLogs()
			if !strings.Contains(logs, tt.wantWarning) {
				t.Errorf("parseRemapInterval(%q) missing %q warning; logs=%q", tt.raw, tt.wantWarning, logs)
			}
			if strings.Contains(logs, tt.raw) {
				t.Errorf("parseRemapInterval(%q) echoed the value; logs=%q", tt.raw, logs)
			}
		})
	}
}

// TestLog_LogsRemapIntervalMode pins the interval-mode label Log emits:
// the "resident-idle" sentinel when the interval is zero, and the duration's
// String() form when scheduled. It guards the cfg.RemapInterval > 0 branch
// (a >= 0 mutation would log "0s" instead of "resident-idle").
func TestLog_LogsRemapIntervalMode(t *testing.T) {
	tests := []struct {
		name     string
		interval time.Duration
		wantMode string
	}{
		{"resident-idle when interval is zero", 0, "resident-idle"},
		{"duration string when scheduled", 24 * time.Hour, "24h0m0s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getLogs := captureLogs(t)
			(&Config{RemapInterval: tt.interval}).Log()
			if logs := getLogs(); !strings.Contains(logs, "remap_interval="+tt.wantMode) {
				t.Errorf("Log logged %q, want remap_interval=%q", logs, tt.wantMode)
			}
		})
	}
}

// TestLog_neverLogsSecrets pins the documented "API tokens are never
// logged" contract: Log emits URLs, dry-run, fallbacks, and the remap
// interval, but must never place the Tautulli API key or Plex token into a log
// attribute.
func TestLog_neverLogsSecrets(t *testing.T) {
	const (
		apiKey = "SECRET-TAUTULLI-API-KEY-sentinel"
		token  = "SECRET-PLEX-TOKEN-sentinel"
	)
	getLogs := captureLogs(t)
	(&Config{
		TautulliURL:    "http://tautulli:8181",
		TautulliAPIKey: masked.NewSecret(apiKey),
		PlexURL:        "http://plex:32400",
		PlexToken:      masked.NewSecret(token),
		RemapInterval:  24 * time.Hour,
	}).Log()
	logs := getLogs()
	if strings.Contains(logs, apiKey) {
		t.Errorf("Log leaked the Tautulli API key into logs: %q", logs)
	}
	if strings.Contains(logs, token) {
		t.Errorf("Log leaked the Plex token into logs: %q", logs)
	}
}

func TestLog_logsConfigAttributes(t *testing.T) {
	live := Config{
		TautulliURL:       "http://tautulli:8181",
		PlexURL:           "http://plex:32400",
		DryRun:            false,
		FallbackTitleYear: true,
		FallbackTitleOnly: true,
		RemapInterval:     24 * time.Hour,
	}
	dry := Config{
		TautulliURL:       "http://localhost:8181",
		PlexURL:           "http://localhost:32400",
		DryRun:            true,
		FallbackTitleYear: false,
		FallbackTitleOnly: false,
	}
	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{"live mode logs tautulli_url", live, "tautulli_url=http://tautulli:8181"},
		{"live mode logs plex_url", live, "plex_url=http://plex:32400"},
		{"live mode logs dry_run=false", live, "dry_run=false"},
		{"live mode logs fallback_title_year=true", live, "fallback_title_year=true"},
		{"live mode logs fallback_title_only=true", live, "fallback_title_only=true"},
		{"dry-run mode logs dry_run=true", dry, "dry_run=true"},
		{"dry-run mode logs fallback_title_year=false", dry, "fallback_title_year=false"},
		{"dry-run mode logs fallback_title_only=false", dry, "fallback_title_only=false"},
		{"dry-run mode logs tautulli_url", dry, "tautulli_url=http://localhost:8181"},
		{"dry-run mode logs plex_url", dry, "plex_url=http://localhost:32400"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getLogs := captureLogs(t)
			cfg := tt.cfg
			cfg.Log()
			if logs := getLogs(); !strings.Contains(logs, tt.want) {
				t.Errorf("Log missing %q; logs=%q", tt.want, logs)
			}
		})
	}
}

// TestLoad_remapIntervalDefaultsToResidentIdle pins that an empty
// REMAP_INTERVAL selects resident-idle mode (RemapInterval == 0), not
// scheduled mode.
func TestLoad_remapIntervalDefaultsToResidentIdle(t *testing.T) {
	t.Setenv("TAUTULLI_API_KEY", "key")
	t.Setenv("PLEX_TOKEN", "token")
	t.Setenv("REMAP_INTERVAL", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	if cfg.RemapInterval != 0 {
		t.Errorf("RemapInterval = %v, want 0 (resident-idle default)", cfg.RemapInterval)
	}
}

// TestLoad_refusesASecretWithNoVisibleCharacter pins envx's rule for a
// required secret with no visible character: a plain variable that is empty
// or holds only spaces, tabs or other invisible characters while its _FILE
// setting is unset, or a file holding only such characters. Load refuses it as
// envx.ErrBlankSecret naming that key and saying it is blank, since such a
// value would only fail upstream authentication. An empty plain variable is
// blank, not missing. A blank file beside a valid inline value is refused too,
// never a fallback.
func TestLoad_refusesASecretWithNoVisibleCharacter(t *testing.T) {
	tests := []struct {
		name, apiKey, token, tokenFile, wantKey string
	}{
		{"an empty api key", "", "real-token", "", "TAUTULLI_API_KEY"},
		{"an empty plex token", "real-key", "", "", "PLEX_TOKEN"},
		{"a whitespace api key", "   ", "real-token", "", "TAUTULLI_API_KEY"},
		{"a tab-only plex token", "real-key", "\t", "", "PLEX_TOKEN"},
		{"a byte-order mark in the plex token's file beside a valid token", "real-key", "real-token", "\ufeff", "PLEX_TOKEN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("TAUTULLI_API_KEY", tt.apiKey)
			t.Setenv("PLEX_TOKEN", tt.token)
			if tt.tokenFile != "" {
				path := filepath.Join(t.TempDir(), "plex_token")
				if err := os.WriteFile(path, []byte(tt.tokenFile), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PLEX_TOKEN_FILE", path)
			}

			_, err := Load()
			if !errors.Is(err, envx.ErrBlankSecret) || !strings.HasPrefix(err.Error(), "secret "+tt.wantKey+":") && !strings.HasPrefix(err.Error(), "secret "+tt.wantKey+" from ") {
				t.Fatalf("Load() error = %v, want envx.ErrBlankSecret naming %s", err, tt.wantKey)
			}
			if !strings.Contains(err.Error(), " is blank (no visible character)") {
				t.Errorf("Load() error = %v, want it to say the secret is blank", err)
			}
		})
	}
}

// TestLoad_readsTheFileBesideAnEmptyPlainValue pins what an operator gets
// who moves a secret into its file but leaves the plain variable set to the
// empty string: the file's value, and one envx.secret.key_ignored warning
// naming both settings, which the docs tell them to clear by unsetting it.
func TestLoad_readsTheFileBesideAnEmptyPlainValue(t *testing.T) {
	rec := capture.Default(t)
	t.Setenv("TAUTULLI_API_KEY", "real-key")
	t.Setenv("PLEX_TOKEN", "")
	path := filepath.Join(t.TempDir(), "plex_token")
	if err := os.WriteFile(path, []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLEX_TOKEN_FILE", path)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v, want the file's token", err)
	}
	if got := cfg.PlexToken.Reveal(); got != "file-token" {
		t.Errorf("PlexToken = %q, want %q from PLEX_TOKEN_FILE", got, "file-token")
	}
	warnings := 0
	for _, r := range rec.Records() {
		if r.Message != "envx.secret.key_ignored" {
			continue
		}
		warnings++
		attrs := map[string]string{}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		if r.Level != slog.LevelWarn || r.NumAttrs() != 2 || attrs["key"] != "PLEX_TOKEN" || attrs["file_key"] != "PLEX_TOKEN_FILE" {
			t.Errorf("envx.secret.key_ignored record = level %v, %d attrs %v; want WARN with key=PLEX_TOKEN file_key=PLEX_TOKEN_FILE only", r.Level, r.NumAttrs(), attrs)
		}
	}
	if warnings != 1 {
		t.Errorf("envx.secret.key_ignored records = %d, want 1", warnings)
	}
}

// TestLoad_maxHistoryRecordsAcceptsPositiveValues pins the pass-through half of
// the MAX_HISTORY_RECORDS sanity cap: a positive value reaches
// Config.MaxHistoryRecords unchanged, and none of these values may trigger the
// non-positive fallback warning. A cap of 1 is the smallest legal value and has
// to survive; treating it as out of range would silently replace an operator's
// deliberate cap with the 500000 default and log a cause that does not apply.
func TestLoad_maxHistoryRecordsAcceptsPositiveValues(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want int
	}{
		{"smallest positive cap", "1", 1},
		{"modest cap", "1000", 1000},
		{"cap above the default", "2000000", 2_000_000},
		{"surrounding spaces tolerated", "  250  ", 250},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getLogs := captureLogs(t)
			t.Setenv("TAUTULLI_API_KEY", "key")
			t.Setenv("PLEX_TOKEN", "token")
			t.Setenv("MAX_HISTORY_RECORDS", tt.raw)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() error: %v", err)
			}
			if cfg.MaxHistoryRecords != tt.want {
				t.Errorf("Load() with MAX_HISTORY_RECORDS=%q: MaxHistoryRecords = %d, want %d",
					tt.raw, cfg.MaxHistoryRecords, tt.want)
			}
			if logs := getLogs(); strings.Contains(logs, "non-positive MAX_HISTORY_RECORDS") {
				t.Errorf("Load() with MAX_HISTORY_RECORDS=%q warned about a non-positive value; logs=%q",
					tt.raw, logs)
			}
		})
	}
}

// TestLoad_maxHistoryRecordsFallsBackToDefault pins the fallback half of the
// MAX_HISTORY_RECORDS sanity cap. A cap of zero or below would abort every run
// at the first history page, so it is replaced by the default and warned about;
// zero belongs to the replaced side, which is what separates a cap the operator
// merely typed wrong from one they meant. An empty or malformed value arrives at
// the same default through envx's own fallback and must NOT carry the
// non-positive warning, since that warning names a cause that does not apply.
func TestLoad_maxHistoryRecordsFallsBackToDefault(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		wantWarn bool
	}{
		{"zero is replaced", "0", true},
		{"negative is replaced", "-1", true},
		{"large negative is replaced", "-500000", true},
		{"empty falls back silently", "", false},
		{"malformed falls back without the non-positive warning", "notanumber", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getLogs := captureLogs(t)
			t.Setenv("TAUTULLI_API_KEY", "key")
			t.Setenv("PLEX_TOKEN", "token")
			t.Setenv("MAX_HISTORY_RECORDS", tt.raw)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() error: %v", err)
			}
			if cfg.MaxHistoryRecords != DefaultMaxHistoryRecords {
				t.Errorf("Load() with MAX_HISTORY_RECORDS=%q: MaxHistoryRecords = %d, want %d (the default)",
					tt.raw, cfg.MaxHistoryRecords, DefaultMaxHistoryRecords)
			}
			logs := getLogs()
			gotWarn := strings.Contains(logs, "non-positive MAX_HISTORY_RECORDS")
			if gotWarn != tt.wantWarn {
				t.Errorf("Load() with MAX_HISTORY_RECORDS=%q: non-positive warning = %v, want %v; logs=%q",
					tt.raw, gotWarn, tt.wantWarn, logs)
			}
		})
	}
}

// unsetEnv makes key absent for the rest of the test: t.Setenv registers the
// cleanup that restores its old value, or its absence, and os.Unsetenv then
// removes it. Setting a secret to the empty string does not stand in for
// this: envx reads an empty secret variable as blank, not as unset.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

// setProxyEnv sets the three proxy keys in both spellings, so a lowercase
// value in the test's own environment cannot shadow the uppercase one.
func setProxyEnv(t *testing.T, httpProxy, httpsProxy, noProxy string) {
	t.Helper()
	for key, v := range map[string]string{"HTTP_PROXY": httpProxy, "HTTPS_PROXY": httpsProxy, "NO_PROXY": noProxy} {
		t.Setenv(key, v)
		t.Setenv(strings.ToLower(key), "")
	}
}

func TestLoad_proxyFromEnvironment(t *testing.T) {
	t.Setenv("TAUTULLI_API_KEY", "key")
	t.Setenv("PLEX_TOKEN", "token")
	setProxyEnv(t, "http://proxy.example:3128", "", "plex.example")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	for target, want := range map[string]string{
		"http://tautulli.example:8181/api/v2": "http://proxy.example:3128",
		"http://plex.example:32400/":          "",
	} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		got, err := cfg.Proxy(req)
		if err != nil {
			t.Fatalf("Proxy(%s) error: %v", target, err)
		}
		if gotS := urlString(got); gotS != want {
			t.Errorf("Proxy(%s) = %q, want %q", target, gotS, want)
		}
	}
}

func TestLoad_noProxyDialsDirect(t *testing.T) {
	t.Setenv("TAUTULLI_API_KEY", "key")
	t.Setenv("PLEX_TOKEN", "token")
	setProxyEnv(t, "", "", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}
	got, err := cfg.Proxy(httptest.NewRequest(http.MethodGet, "http://tautulli.example:8181/", nil))
	if err != nil || got != nil {
		t.Errorf("Proxy() = %v, %v; want nil, nil with no proxy set", got, err)
	}
}

// TestLoad_malformedProxyRefusesToStart pins the start refusal: the error
// names the key and never echoes the value, which can hold a password.
func TestLoad_malformedProxyRefusesToStart(t *testing.T) {
	t.Setenv("TAUTULLI_API_KEY", "key")
	t.Setenv("PLEX_TOKEN", "token")
	const value = "user:s3cret@proxy.example:3128"
	setProxyEnv(t, "", value, "")

	cfg, err := Load()
	if err == nil {
		t.Fatalf("Load() = %+v, nil; want a refusal for a malformed HTTPS_PROXY", cfg)
	}
	if !strings.Contains(err.Error(), "HTTPS_PROXY") {
		t.Errorf("Load() error %q does not name HTTPS_PROXY", err)
	}
	if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "proxy.example") {
		t.Errorf("Load() error %q echoes the value", err)
	}
}

func urlString(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}

# Security

This page covers how tautulli-remap handles your Tautulli API key and Plex token, a hardened compose setup, and what the image contains.

## Credentials and network

- tautulli-remap opens no port. It connects out only to the Tautulli and Plex addresses you set, through the proxy in `HTTP_PROXY` or `HTTPS_PROXY` if you set one.
- It never logs the API key or the token. The startup line that lists the settings leaves both out, and the two addresses too, since one can hold a password.
- The Plex token travels in the `X-Plex-Token` request header, never in the address. Tautulli's API takes its key in the address, so the app removes the key from every error message and log line.
- The Tautulli client follows no redirect, and the Plex client only one below the address in `PLEX_URL`, so the key and token never go to another host.
- A rating key must be a number before it goes into a request path, which blocks path traversal.
- Every request has a time limit and every answer a size limit. A Tautulli request stops after 2 minutes at most, and a Tautulli answer is read up to 30 MB.
- Reads from Tautulli and Plex are retried with growing delays, and a server's `Retry-After` is honored. Changes to Tautulli are never retried.
- Titles from Plex are treated as untrusted text before they reach the logs.
- The code uses no `unsafe`, `reflect` or `os/exec`. Besides the key and token files you name, it writes only its health file, `/dev/shm/tautulli-remap.healthy`, its run lock, `/tmp/.remap.lock`, and its state file, `/config/state.json`.

## Hardened compose setup

Add these lines to the service in `compose.yaml`. [Hardening a compose file](https://github.com/cplieger/docs/blob/main/docs/hardening.md) explains each setting.

```yaml
services:
  tautulli-remap:
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - "no-new-privileges:true"
    tmpfs:
      - "/tmp:size=16m"
```

With `read_only: true`, the 16 MB `/tmp` tmpfs holds the run lock only, which keeps two passes from running at once. The health file goes to `/dev/shm`, which stays writable under a read-only root, so the health check never depends on the tmpfs. Keep the `/config` volume from the example compose file. A volume stays writable under a read-only root, and the state file lives there. Without it, every pass fails, because the state file cannot be saved.

## What the image contains

The image is `gcr.io/distroless/static-debian13:nonroot` with one static Go binary, built from the `golang` Alpine image. It runs as the base image's `nonroot` user and has no shell or package manager. The binary links these modules:

- [cplieger/go/health/v2](https://github.com/cplieger/go/tree/main/health), the health file and its probe
- [cplieger/go/outbound](https://github.com/cplieger/go/tree/main/outbound), the HTTP clients, retries and key removal from errors
- [cplieger/go/core](https://github.com/cplieger/go/tree/main/core), keeping the key and token out of the logs
- [cplieger/plexapi](https://github.com/cplieger/plexapi), the Plex client
- [cplieger/go/scheduler](https://github.com/cplieger/go/tree/main/scheduler), the timer and the run lock
- [cplieger/go/filesafe](https://github.com/cplieger/go/tree/main/filesafe), the state file's atomic writes and bounded reads
- [cplieger/go/envx](https://github.com/cplieger/go/tree/main/envx), reading the settings and secret files
- [cplieger/go/slogx](https://github.com/cplieger/go/tree/main/slogx), the log setup
- [cplieger/go/textsafe](https://github.com/cplieger/go/tree/main/textsafe), cleaning Plex titles for the logs
- [cplieger/go/keyenc](https://github.com/cplieger/go/tree/main/keyenc), the keys of the title lookup tables
- [golang.org/x/sync](https://pkg.go.dev/golang.org/x/sync), running Plex requests in parallel

The tests also use [rapid](https://github.com/flyingmutant/rapid), which is not in the image. The license text of every bundled component is in the image under `/usr/share/licenses/`. [Renovate](https://github.com/renovatebot/renovate) keeps the dependencies up to date, pinned by digest or version.

Live scan results are on the repository's Security tab.

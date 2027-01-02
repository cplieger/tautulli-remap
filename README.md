# tautulli-remap

> **This repository is archived.** Tautulli can start a script each time Plex adds a title, so this job needs no container of its own. [Repair the history with a script](docs/script.md) has the script and shows how to set it up. The images can still be pulled, but they get no more updates.
>
> This page describes version 3, which exists only as test versions. `latest` is version 2.4.5, and [its own page](https://github.com/cplieger/tautulli-remap/blob/main/README.md) fits it.

[![Image Size](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/tautulli-remap/badges/size.json)](https://github.com/cplieger/tautulli-remap/pkgs/container/tautulli-remap) [![Platforms](https://img.shields.io/badge/platforms-amd64%20%7C%20arm64-blue)](https://github.com/cplieger/tautulli-remap/pkgs/container/tautulli-remap) [![base: Distroless](https://img.shields.io/badge/base-Distroless_nonroot-4285F4?logo=google)](https://github.com/cplieger/tautulli-remap/blob/main/Dockerfile) [![Mutation](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/tautulli-remap/badges/mutation.json)](https://github.com/cplieger/tautulli-remap/issues?q=label%3Agremlins-tracker) [![SBOM](https://img.shields.io/badge/SBOM-SPDX-1D4ED8)](https://github.com/cplieger/tautulli-remap/releases)

<!-- hub-overview BEGIN -->
tautulli-remap reconnects your Tautulli watch history and statistics to the right movies and shows after you move, re-add or reorganize your Plex libraries. It updates Tautulli only, and never changes your Plex library or your files.

## What it does

tautulli-remap keeps your Tautulli history attached to your library.

- Finds history entries for a movie or show no Plex library lists.
- Matches each one by its TMDB, TVDB, IMDb or Plex metadata ID, then by title and year.
- Fixes each matched show's seasons and episodes too.
- Changes nothing when another Plex server answers or a library suddenly shrinks.
- Previews every change by default, and backs up Tautulli first.

It runs a pass on a timer you set, or only when you start one. [How tautulli-remap works](docs/how-it-works.md) explains each step.

## Who it is for

tautulli-remap is built for people who run Tautulli beside a Plex Media Server and have moved files, re-added content or rebuilt a library. It covers movie and TV libraries, not music or photos. Without it, you would click Fix Match on each broken item in Tautulli, one at a time.

You need a Tautulli instance and its API key, and a Plex Media Server and a Plex token for it.

Consider [SwiftPanda16's metadata update script](https://gist.github.com/JonnyWong16/f554f407832076919dc6864a78432db2) if you also need to fix a music library's history. It is one Python file you run by hand.

tautulli-remap is free software under the GPL-3.0-or-later license.
<!-- hub-overview END -->

## Quick start

The image is on GitHub Container Registry and on Docker Hub as `cplieger/tautulli-remap`, for `amd64` and `arm64`. This is the [`compose.yaml`](compose.yaml) in this repository.

```yaml
services:
  tautulli-remap:
    image: ghcr.io/cplieger/tautulli-remap:latest
    container_name: tautulli-remap
    restart: unless-stopped
    # Run "sudo mkdir -p /opt/appdata/tautulli-remap && sudo chown 1000:1000 /opt/appdata/tautulli-remap"
    # before the first start, or every pass fails. If .env sets PUID and PGID, use those numbers.
    user: "${PUID:-1000}:${PGID:-1000}"

    # Put these four values in a .env file beside this file before the first start.
    environment:
      - TAUTULLI_URL  # the address you open Tautulli at, such as http://192.0.2.10:8181, read from .env
      - TAUTULLI_API_KEY  # the API key on Tautulli's Settings, Web Interface page, read from .env
      - PLEX_URL  # the address you open Plex at, such as http://192.0.2.10:32400, read from .env
      - PLEX_TOKEN  # your Plex token, read from .env. Find it with https://support.plex.tv/articles/204059436-finding-an-authentication-token-x-plex-token/
      - "REMAP_INTERVAL=24h"  # a pass at start, then once a day. "off" waits for you to start each pass, see docs/configuration.md
      - "DRY_RUN=true"  # preview only. Set it to false to apply the changes

    volumes:
      - "/opt/appdata/tautulli-remap:/config"  # the Plex server it pinned and how many items each library held
```

1. Create a folder named `tautulli-remap` and save the compose block above as `compose.yaml` in it.
2. Create the folder for the state file and give it to the container user: `sudo mkdir -p /opt/appdata/tautulli-remap && sudo chown 1000:1000 /opt/appdata/tautulli-remap`. If your `.env` sets `PUID` and `PGID`, use those numbers instead of `1000`.
3. In Tautulli, open Settings, then Web Interface, and copy the API key.
4. Find your Plex token with Plex's guide, [Finding an authentication token](https://support.plex.tv/articles/204059436-finding-an-authentication-token-x-plex-token/).
5. Create a file named `.env` beside `compose.yaml` with these four lines:

   ```sh
   TAUTULLI_URL=http://192.0.2.10:8181
   TAUTULLI_API_KEY=your-tautulli-api-key
   PLEX_URL=http://192.0.2.10:32400
   PLEX_TOKEN=your-plex-token
   ```

   Use the addresses you open Tautulli and Plex at from another device on your network, with `http://` and the port, not `localhost`.
6. Run `docker compose up -d`.

The first pass starts right away and only previews. Run `docker logs tautulli-remap`. You should see `pinned this Plex server`, then one `remap` line for each item it would fix, with its title, old key, new key and match method. The pass ends with a `scan complete` line. If you see `failed to get history`, check the Tautulli address and API key.

## Apply the changes

When the `remap` lines look right, set `DRY_RUN=false` in `compose.yaml` and run `docker compose up -d` again. Before its first change, each pass asks Tautulli to back up its database. If that backup fails, the pass stops without changing anything.

When two Plex items share a title and year, tautulli-remap does not guess between them. Unless a metadata ID matches, that entry stays as it is and gets a `no match` line in the log. [How tautulli-remap works](docs/how-it-works.md) explains each match method.

After it updates history, it empties Tautulli's whole recently added list, because entries there can still point at old items. Tautulli's API cannot remove single entries. Tautulli fills the list again from Plex. A later pass finds nothing left to fix and changes nothing.

## Configuration reference

Settings are environment variables. The container reads them when it starts, so run `docker compose up -d` after a change.

| Variable | Description | Default |
| --- | --- | --- |
| `TAUTULLI_URL` | Address of your Tautulli instance, with `http://` and the port | `http://tautulli:8181` |
| `TAUTULLI_API_KEY` | Tautulli API key, from Settings, Web Interface. `TAUTULLI_API_KEY_FILE` reads it from a file instead | required |
| `PLEX_URL` | Address of your Plex Media Server, with `http://` and the port | `http://plex:32400` |
| `PLEX_TOKEN` | Plex token for that server. `PLEX_TOKEN_FILE` reads it from a file instead | required |
| `REMAP_INTERVAL` | Time between passes, such as `24h` or `6h30m`. `off` turns the timer off, so passes run only when you or a scheduler start one | `off` |
| `DRY_RUN` | `true` only logs what would change. `false` applies it | `true` |
| `FALLBACK_TITLE_YEAR` | Match by title and year when no metadata ID matches | `true` |
| `FALLBACK_TITLE_ONLY` | Match by title alone as a last resort, which can pick the wrong item | `false` |
| `MAX_HISTORY_RECORDS` | A pass stops without changes when Tautulli's history holds more entries than this | `500000` |
| `TAUTULLI_API_KEY_FILE` | File holding the Tautulli API key, such as a Docker secret. It wins over `TAUTULLI_API_KEY` | _(unset)_ |
| `PLEX_TOKEN_FILE` | File holding the Plex token, on the same terms as `TAUTULLI_API_KEY_FILE` | _(unset)_ |
| `HTTP_PROXY` | Proxy for requests to `http://` addresses, such as `http://proxy.example:3128` | _(unset)_ |
| `HTTPS_PROXY` | Proxy for requests to `https://` addresses | _(unset)_ |
| `NO_PROXY` | Comma-separated hosts, domains or IP ranges reached without the proxy. Localhost is never proxied | _(unset)_ |

| Mount | Description |
| --- | --- |
| `/config` | `state.json`, the Plex server the app pinned and how many items each library listed at the last pass. Keep it across updates. |

tautulli-remap opens no port. [Configuration](docs/configuration.md) covers the run modes, starting passes from your own scheduler, reading the key and token from files, the state volume and the outbound proxy.

## Security

tautulli-remap opens no port, and connects out only to the Tautulli and Plex addresses you set, through the proxy you set if any. It never logs your API key or Plex token. It sends the token in a request header, and removes the key from every error it logs. Over a plain `http://` address, both cross your network unencrypted. Set `TAUTULLI_API_KEY_FILE` and `PLEX_TOKEN_FILE`, and remove the plain `TAUTULLI_API_KEY` and `PLEX_TOKEN` entries, to keep them out of `docker inspect`. The image runs as a non-root user and has no shell or package manager. [Security](docs/hardening.md) has a hardened compose setup and lists what the image contains.

## Troubleshooting

With `REMAP_INTERVAL` set to a duration, the container turns unhealthy when passes keep failing or have stopped. The next good pass makes it healthy again. With `REMAP_INTERVAL=off`, the container stays healthy even when a pass fails. Start the pass with `docker exec tautulli-remap /tautulli-remap trigger` and read its exit code, 0 for success and 1 for failure.

- The container restarts in a loop with `failed to load configuration`, and the error names `TAUTULLI_API_KEY`, `PLEX_TOKEN` or a `_FILE` setting. It says what is wrong and ends with the fix, such as `point PLEX_TOKEN_FILE at a file holding the secret` ([Read the key and token from files](docs/configuration.md#read-the-key-and-token-from-files)). When `.env` sets a variable the error calls missing, list it under the service's `environment:` in `compose.yaml`. Then run `docker compose up -d`.
- The container restarts in a loop with `failed to load configuration`, and the error names a proxy setting such as `HTTPS_PROXY`. That proxy address is malformed. Correct it as [Outbound proxy](docs/configuration.md#outbound-proxy) shows, then run `docker compose up -d`.
- The log says `failed to get history`. The Tautulli address or API key is wrong, or Tautulli is down.
- The log says `Plex refused the identity read or did not answer as Plex`. `PLEX_URL` or `PLEX_TOKEN` is wrong, or something other than Plex answers at that address.
- The log says `cannot reach Plex`. Plex is down or overloaded, or the container cannot reach `PLEX_URL`.
- The log says `Plex answered as another server than the one this app pinned`. `PLEX_URL` reaches another Plex server. If you want that one, remove `state.json`.
- The log says `a Plex library lists far fewer items than at the last pass` or `lists no items`. Check that its storage is mounted. If it shrank on purpose, remove `state.json`. Remove from Plex a library you keep empty.
- The log says `cannot read the state file` or `cannot save the state file`. Remove a damaged `state.json`, or run the Quick start `chown` again. [The state file](docs/how-it-works.md#the-state-file) has more.
- The log says `another remap pass is already running`. Start the pass again once the running one ends.

## Monitoring

tautulli-remap serves no metrics and ships no alert rules. With your own scheduler, read the exit code of `tautulli-remap trigger`. The image has a Docker healthcheck. [Knowing the app is alive](docs/monitoring.md#knowing-the-app-is-alive) explains what the healthcheck checks and who hears about a failed pass.

## Documentation

- [How tautulli-remap works](docs/how-it-works.md) explains each pass and match method, for anyone asking why an item did or did not move.
- [Configuration](docs/configuration.md) covers run modes, external schedulers, secret files and the state volume.
- [Security](docs/hardening.md) covers credential handling, a hardened compose setup and what the image contains.
- [Monitoring](docs/monitoring.md) says what tells you a pass failed, in each run mode.

## Credits

tautulli-remap repairs history through the API of [Tautulli](https://github.com/Tautulli/Tautulli), and all credit for Tautulli goes to its maintainers. Its matching order, with title-and-year and title-only fallbacks, a dry run switch and a backup before writing, follows [SwiftPanda16's Tautulli rating key update script](https://gist.github.com/JonnyWong16/f554f407832076919dc6864a78432db2).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## Disclaimer

This project is built with care and follows security best practices, but it is intended for personal / self-hosted use. No guarantees of fitness for production environments. Use at your own risk.

This project was built with AI assistance. The human maintainer defines architecture, supervises implementation, and makes all final decisions.

## License

GPL-3.0-or-later. See [LICENSE](LICENSE). The image carries the license text of every bundled component under `/usr/share/licenses/`.

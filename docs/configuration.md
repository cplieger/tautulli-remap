# Configuration

This page covers the run modes, starting passes from your own scheduler, reading the API key and token from files, the state volume and the outbound proxy. Every setting and its default is in the README's [Configuration reference](../README.md#configuration-reference).

## Run modes

`REMAP_INTERVAL` decides when passes run.

- A duration, such as `24h`, `6h30m` or `30m`, turns on the built-in timer. The first pass runs when the container starts, and each next pass one interval after the previous one ends. An interval under 1 second counts as 1 second.
- `off`, `disabled`, `0` or `0s`, or no value at all, turns the timer off. The container stays running and healthy, and a pass runs only when something triggers it.
- A value that is not a valid duration, or a negative one, logs a warning and works like `off`.

In either mode you can start a pass by hand in the running container:

```sh
docker exec tautulli-remap /tautulli-remap trigger
```

The command waits for the pass and exits with its result, as listed in [Health and exit codes](how-it-works.md#health-and-exit-codes).

To run one pass and leave no container running, start a one-off container from the folder that holds `.env`:

```sh
docker run --rm --env-file .env --user 1000:1000 -v /opt/appdata/tautulli-remap:/config ghcr.io/cplieger/tautulli-remap:latest trigger
```

It previews only, because `DRY_RUN` defaults to `true`. Add `-e DRY_RUN=false` before the image name to apply the changes. It uses the same [state volume](#the-state-volume) as the example compose file, so its checks compare against the same saved values. If your `.env` sets `PUID` and `PGID`, use those numbers in `--user`.

## Start passes from your own scheduler

Set `REMAP_INTERVAL` to `off` and let a scheduler run the trigger command. With [Ofelia](https://github.com/mcuadros/ofelia), add labels to the service. This example runs a pass at 03:00 every day:

```yaml
services:
  tautulli-remap:
    image: ghcr.io/cplieger/tautulli-remap:latest
    environment:
      REMAP_INTERVAL: "off"  # no built-in timer, wait for a trigger
      DRY_RUN: "false"
      # ... other env vars
    labels:
      ofelia.enabled: "true"
      ofelia.job-exec.tautulli-remap.schedule: "0 0 3 * * *"
      ofelia.job-exec.tautulli-remap.command: "/tautulli-remap trigger"
```

The container stays healthy whatever a pass's result, and your scheduler reads each pass's exit code. Set it to notify you on a non-zero exit, because nothing else does. A pass the scheduler starts while another pass runs is refused and exits with code 1, as [One pass at a time](how-it-works.md#one-pass-at-a-time) describes.

## Read the key and token from files

`TAUTULLI_API_KEY_FILE` and `PLEX_TOKEN_FILE` name a file that holds the value, such as a Docker or Podman secret.

- A file setting that is present decides the value, even when the plain variable is also set. A file setting that is empty or holds only white space stops the container at start, and the plain variable is not used instead.
- With both set, the log says `envx.secret.key_ignored` and names both settings. A plain variable set to an empty value counts as set. When you move a value into a file, remove the plain variable's `environment:` entry and its `.env` value.
- One trailing line ending is removed from the file's content, and every other byte is kept.
- A file that is empty or holds only white space, such as line breaks, or default-ignorable characters, such as a byte-order mark, stops the container at start.
- The path must be written plainly, with no `..` and no doubled or trailing `/`.

With a compose secret named `tautulli_api_key`, set `TAUTULLI_API_KEY_FILE=/run/secrets/tautulli_api_key`, as [Secrets in files](https://github.com/cplieger/docs/blob/main/docs/hardening.md#secrets-in-files) shows.

With its `_FILE` setting unset, a plain `TAUTULLI_API_KEY` or `PLEX_TOKEN` that is empty or holds only white space or default-ignorable characters stops the container at start too. The error names the variable and says the secret is blank.

## The state volume

tautulli-remap keeps its state file at `/config/state.json`, so map a host folder to `/config` and keep it across updates. The container user must own that folder. With the example compose file, run `sudo mkdir -p /opt/appdata/tautulli-remap && sudo chown 1000:1000 /opt/appdata/tautulli-remap` before the first start. If your `.env` sets `PUID` and `PGID`, use those numbers instead of `1000`. Without a folder the app can write, every pass fails with `cannot save the state file; check that the /config volume is writable`.

With a named Docker volume instead of a host folder, leave out the `user:` line. The image's `/config` folder belongs to the image's own user, so a new named volume starts writable for it.

To reset the pinned server and the saved library counts, remove `state.json` from that folder, as [Start over](how-it-works.md#start-over) describes.

## Outbound proxy

`HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` send the requests to Tautulli and Plex through a proxy. The app reads them once at start.

- `HTTP_PROXY` is used for an `http://` address and `HTTPS_PROXY` for an `https://` one. Each must be an `http://` or `https://` address with a host and an optional port, such as `http://proxy.example:3128`. A user name and password before the host, such as `http://user:password@proxy.example:3128`, are sent to the proxy.
- `NO_PROXY` lists hosts, domains or IP ranges, separated by commas, that are reached directly. Localhost and loopback addresses are never proxied. The app does not check `NO_PROXY`: an entry it cannot read is skipped, so that host goes through the proxy.
- The lowercase forms `http_proxy`, `https_proxy` and `no_proxy` win over the uppercase ones when both are set.
- A malformed `HTTP_PROXY` or `HTTPS_PROXY`, such as `proxy.example:3128` without `http://` or a `socks5://` address, stops the container at start. The log names the setting whose value is refused, or every proxy setting you set when no single one is at fault. It never shows a value, because a proxy address can hold a password.

With none of them set, the app connects to Tautulli and Plex directly.

## Other settings

- `TAUTULLI_URL` can include Tautulli's URL base, such as `http://192.0.2.10:8181/tautulli`, with no trailing `/`.
- `PLEX_URL` can include the path a reverse proxy serves Plex under. A user, a password, a query or a fragment in it stops the container at start.
- `MAX_HISTORY_RECORDS` set to 0 or a negative number logs a warning and uses the default, 500,000.
- Logs are text at the info level, with times in UTC. `TZ` has no effect.

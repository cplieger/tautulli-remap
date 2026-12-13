# How tautulli-remap works

This page explains what one pass of tautulli-remap does, how it matches an item and what it changes in Tautulli. Read it when you want to know why an item did or did not move.

## Why history breaks

Plex gives every movie, show, season and episode an internal ID, its rating key. When you move files, re-add content or rebuild a library, Plex creates new items with new rating keys. Tautulli's history still points at the old keys, so those plays no longer link to anything in your library.

## One pass, step by step

Before step 1, tautulli-remap asks your Plex server which server it is. If Plex does not answer, answers that the token is wrong, or something other than Plex answers at `PLEX_URL`, the pass fails there and names Plex in the log. The first pass pins the server that answers. If a later pass meets another server, it stops there too, as [Checks before anything changes](#checks-before-anything-changes) describes.

1. It reads Tautulli's watch history for movies and TV episodes, 1,000 entries per request, half a second apart. Episodes are grouped under their show. If the history holds more entries than `MAX_HISTORY_RECORDS`, the pass stops here. If the history is empty, the pass ends here with nothing to fix.
2. It reads every movie and TV library in Plex to the end, to build its lookup tables. If one library's read fails or ends short of the count Plex gave, the pass stops. A table missing those items could make an item Plex still holds look stale, or match an item to the wrong title. Then it runs the library size check and saves the [state file](#the-state-file). A history entry is stale when no library listed its rating key.
3. It resolves stale shows through their episodes. A show that Plex names under its old key is still in your library, so it is no longer stale.
4. It matches every stale item with the methods below.
5. If anything matched, it reads every library again. A library that changes during a read can miss an item, so a match whose old key this second read lists is dropped. Then, with `DRY_RUN=false`, it backs up Tautulli's database and updates each match. With `DRY_RUN=true`, it only logs each match.
6. If it updated anything, it clears Tautulli's recently added list.

Each pass that gets past its checks ends with a `scan complete` line. A pass that stops early logs its reason instead. The `scan complete` line counts the entries read, the stale, matched and unmatched ones, and the updates made and failed. Each stale item no method could match gets its own `no match` line with its title, year and old key.

## Checks before anything changes

A full read of a Plex library does not say which Plex server answered. A library whose storage is not mounted lists no items, just as an empty library does. In both cases, history entries for items your Plex still holds would look stale and could be matched to the wrong item. Two checks stop the pass before that happens.

- The server check. Every Plex server has its own ID, its machine identifier, which it sends in the answer before step 1. The app saves that ID in the state file, which pins the app to that server. A later pass whose Plex answers with another identifier stops before it reads Tautulli. It logs `Plex answered as another server than the one this app pinned` with both identifiers.
- The library size check. A movie or TV library that lists no items stops the pass before any change, whether the app has seen it before or not. So does a library that lists fewer than half the items it listed at the last pass that got past this check. A library missing from Plex's list of libraries counts as listing none. A library the app has not seen before that lists items is recorded, not checked.

For example, a library that listed 10 items passes with 5 and stops the pass with 4. A library that listed 3 stops it with 1, and one that listed 2 passes with 1. Each library that lists nothing gets a `Plex library lists no items` line with its title and key, and the pass logs `a Plex movie or show library lists no items` and fails. Each library that shrank or is missing gets a `Plex library shrank since the last pass` line with its title, key and both counts, and the pass logs `a Plex library lists far fewer items than at the last pass` and fails.

A pass that a check stops makes no backup and changes nothing in Tautulli. It leaves the state file as it was, so the next pass checks against the same saved values. A library that lists nothing stops every pass until it lists an item. Check that its storage is mounted, and remove from Plex a library you keep empty. When a library shrank or went away on purpose, [start over](#start-over).

## Match methods, most precise first

The first method that finds a match wins.

1. Episode ID, for shows. tautulli-remap asks Plex which show now holds one of the show's watched episodes, by that episode's Plex metadata ID. It keeps up to 5 episode IDs per show to try. Tautulli's history stores each episode's own metadata ID, not the show's. This finds a show whose history holds only episode IDs, as long as one of them still resolves in Plex. The match is exact.
2. Metadata ID. The item's ID from its metadata source, such as themoviedb, thetvdb, IMDb or Plex. This covers movies, and shows whose history still carries a show-level ID, for example from the legacy `thetvdb` agent. The new item must be the same type, movie or show.
3. Title and year, when `FALLBACK_TITLE_YEAR` is `true`, the default. Titles are compared without case or surrounding spaces, within the same type.
4. Title only, when `FALLBACK_TITLE_ONLY` is `true`. It is off by default, because a remake or a reboot with the same title can match the wrong item. It stays within the same type.

No method ever returns the item's old key. Two Plex items can share one lookup value, such as the same title and year. tautulli-remap then drops that value rather than guess between the items, and the other methods still apply. A metadata ID can still match one of them. A shared title and year logs `title+year index shadow; refusing to match this ambiguous slot`.

## What changes in Tautulli

tautulli-remap works through Tautulli's standard API, so Tautulli's raw SQL access, the `api_sql` setting, stays off.

- Before the first update, it calls Tautulli's `backup_db` command, which saves a copy of Tautulli's database. If the backup fails, the pass stops without changing anything. A dry run or a pass with nothing to fix takes no backup.
- For each match, it calls `update_metadata_details` with the old and the new rating key. For a show, Tautulli also updates the show's seasons and episodes, so one match brings back the whole show.
- After 10 failed updates in a row, it stops the pass.
- Updates already made stay in place when a later one fails. The backup is how you return to the state before the pass.
- After at least one update, it calls `delete_recently_added`, which empties Tautulli's whole recently added list. The API has no way to remove single entries. Tautulli fills the list again from Plex. A dry run logs `(dry run) would clear recently added items` instead.

A fixed item is no longer stale, so running a pass again is safe and changes nothing that is already right.

## When a pass counts as failed

A pass fails in these cases:

- another pass holds the run lock
- Plex does not answer the identity read that opens the pass, or something other than Plex answers it
- Plex answers as another server than the one the app pinned
- a library lists no items, or fewer than half the items it listed at the last pass
- the state file cannot be read or saved
- Tautulli or Plex returns an error before matching
- the backup fails
- 10 updates fail in a row
- clearing the recently added list fails
- updates failed and none succeeded

A pass where some updates succeed and some fail counts as a success, and the next pass retries what is left. A pass that leaves items unmatched and updates nothing also counts as a success.

## The state file

tautulli-remap keeps the file `/config/state.json` between passes. It holds the machine identifier of the Plex server the app pinned. It also holds the title and item count of each movie and TV library, as the last pass that got past both checks listed them.

- With no file, the first pass that reaches Plex saves the server that answered, before it reads Tautulli, and logs `pinned this Plex server`.
- A pass saves the library counts after both checks, before it matches anything. A dry run saves them too, so the first pass that applies changes is already checked.
- A pass that ends in step 1, fails in step 2 or is stopped by a check does not save the counts.
- The file is replaced in one step, so a crash leaves the old file or the new one.
- A file the app cannot read fails every pass with `cannot read the state file; remove it to start over`. The app never rewrites that file.
- A file the app cannot write fails the pass with `cannot save the state file; check that the /config volume is writable`, before any backup or change.

### Start over

Remove `state.json` from the folder you mapped to `/config`, which is `/opt/appdata/tautulli-remap` in the example compose file. The image has no shell, so do this on the host. The next pass pins the server that answers and records the libraries as they are. That pass has no counts to compare, so run it with `DRY_RUN=true` and read its `remap` lines before you apply changes. Start over after you move to another Plex server, delete a library on purpose, or change to a Plex token that sees fewer libraries.

## One pass at a time

Passes take a lock on `/tmp/.remap.lock`, so the built-in timer, a scheduler's trigger and a manual `docker exec` never run two passes at once. A pass that finds the lock taken stops before it contacts Tautulli or Plex and logs `another remap pass is already running; refusing overlapping run`. A refused trigger exits with code 1. A refused timed pass counts toward the unhealthy threshold. Start the pass again once the running one ends.

## Health and exit codes

The image's healthcheck runs `tautulli-remap health` every 30 seconds, which exits with code 0 when healthy and 1 when not. It passes while the file `/dev/shm/tautulli-remap.healthy` exists, and in timed mode while that file is also fresh. Only the running app writes that file, and it removes the file when it shuts down. If the file cannot be written, the healthcheck passes and the log says so once.

- With `REMAP_INTERVAL` set to a duration, the app marks itself healthy at start. It does so again after each successful pass, including a pass with nothing to fix. After 3 failed passes in a row it marks itself unhealthy. If no pass succeeds for 3 intervals, counted from the end of the last good pass, the file goes stale and the healthcheck fails too. Each next pass starts one interval after the previous one ends, so the file can go stale before the third failed pass is counted, or while a pass that runs longer than 2 intervals is still running. A pass that a shutdown interrupts counts as neither a success nor a failure.
- With `REMAP_INTERVAL=off`, the app marks itself healthy at start and stays healthy while it runs.

`tautulli-remap trigger` runs one pass in a second process and reports by its exit code alone. It never changes the container's health, whatever its result. It exits with one of these codes:

| Code | Meaning |
| --- | --- |
| `0` | The pass succeeded |
| `1` | The pass failed or was refused |
| `3` | A shutdown interrupted the pass before it finished. Run it again |

[Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) says who is told when passes fail or stop, in each run mode.

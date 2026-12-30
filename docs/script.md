# Repair the history with a script

Plex gives a movie or show a new number when it is added again. The watch history in Tautulli then points at the old number. [`remap.py`](remap.py) points it at the new one. Tautulli starts the script by itself each time Plex adds a title.

I tested the script with Tautulli 2.19.2 in Tautulli's own Docker image. It uses only Python's standard library, which that image contains.

## Set it up

1. Save the script as `scripts/remap.py` in the folder that is mounted at `/config`. Tautulli's user must be able to read it.
2. Look at what it would change. Without `--do` it changes nothing:

   ```sh
   docker exec -u tautulli tautulli python3 /config/scripts/remap.py
   ```

3. In Tautulli, open **Settings**, then **Notification Agents**, and add a **Script** agent.
4. Set **Script Folder** to `/config/scripts`, **Script File** to `remap.py` and **Script Timeout** to `900`.
5. On the **Triggers** tab, select **Recently Added**.
6. On the **Arguments** tab, enter `--do` for **Recently Added**, then save.

Tautulli starts the script about five minutes after Plex adds a title. The script checks every movie and show you ever watched, so the next new title also repairs one that an earlier run missed.

## What it does and does not do

- It finds a title again by the ID that Plex gives it. That ID stays the same when you add the title again.
- It makes a backup of Tautulli's database before it changes anything.
- It hands each title to Tautulli's own repair, which pairs the episodes of a show by season and number. If the new entry numbers its episodes differently, a play can end up at another episode.
- If Plex has only some episodes of a show when the script runs, the other episodes keep their old numbers in the history, although the show has moved.
- It leaves a title alone when Plex has it twice or no longer has it.
- It stops without a change when many numbers belong to other titles, as after a start with a new Plex database.
- It does not repair titles without an ID of Plex's own, such as home videos and libraries that still use one of Plex's older agents. tautulli-remap also matched by TMDB, TVDB and IMDb ID, and by title and year.
- It cannot reach a Tautulli that serves HTTPS itself. Behind a reverse proxy it works.
- It follows no redirect, so the address of your Plex server in Tautulli has to be the final one.

To stop using it, delete the agent in Tautulli.

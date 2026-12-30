#!/usr/bin/env python3
"""Point Tautulli's history at a title's new number after Plex added the title again.

Tautulli starts it by itself: a notification agent "Script" with the trigger "Recently Added", the argument --do for
that trigger and a script timeout of 900. Without --do it only says what it would change.
"""
import configparser
import fcntl
import json
import os
import sqlite3
import sys
import time
from urllib.error import HTTPError
from urllib.parse import urlencode
from urllib.request import HTTPRedirectHandler, Request, build_opener

DO = "--do" in sys.argv
cfg = configparser.ConfigParser(interpolation=None, strict=False)
cfg.read("/config/config.ini")


def setting(name, section, key):
    """What Tautulli hands to a script it starts, or its own settings when a person starts it."""
    return (os.environ.get(name) or cfg[section][key]).strip('"')


TAUTULLI = os.environ.get("TAUTULLI_URL") or "http://127.0.0.1:8181"
PLEX, TOKEN = setting("PLEX_URL", "PMS", "pms_url").rstrip("/"), setting("PLEX_TOKEN", "PMS", "pms_token")
KEY = setting("TAUTULLI_APIKEY", "General", "api_key")


class Stay(HTTPRedirectHandler):
    """No redirect is followed: it would carry the keys to another address."""
    def redirect_request(self, *_):
        return None


def get(url, headers=None, **query):
    with build_opener(Stay).open(Request(f"{url}?{urlencode(query)}", headers=headers or {}), timeout=60) as answer:
        return json.load(answer)


def plex(path, **query):
    found = get(PLEX + path, {"X-Plex-Token": TOKEN, "Accept": "application/json"}, **query)
    return found["MediaContainer"].get("Metadata", [])


def tautulli(cmd, **query):
    answer = get(TAUTULLI + "/api/v2", apikey=KEY, cmd=cmd, **query)["response"]
    if answer["result"] != "success":
        raise SystemExit(f"Tautulli refused {cmd}: {answer['message']}")


def places(ids):
    """For Plex's ID of a movie or an episode, the numbers of the movies or shows it stands under now."""
    found = {}
    for i in range(0, len(ids), 50):
        for m in plex("/library/all", guid=",".join(ids[i:i + 50])):
            if m["type"] in ("movie", "episode"):  # a movie's trailers have its ID too
                found.setdefault(m["guid"], set()).add(int(m.get("grandparentRatingKey") or m["ratingKey"]))
    return found


def moved(db):
    """Every watched movie and show that Plex now lists under another number."""
    watched = {}
    for old, kind, title, guid in db.execute("""
            SELECT DISTINCT CASE media_type WHEN 'movie' THEN rating_key ELSE grandparent_rating_key END,
                            CASE media_type WHEN 'movie' THEN 'movie' ELSE 'show' END,
                            CASE media_type WHEN 'movie' THEN title ELSE grandparent_title END, guid
            FROM session_history_metadata WHERE media_type IN ('movie', 'episode') AND guid LIKE 'plex://%'"""):
        watched.setdefault(old, (kind, title, []))[2].append(guid)
    # The ID stays when a title is added again. A show is known by its episodes, since the history has no ID for it.
    # Twenty of them do for most. When none of the twenty stands under the old number, all are asked for: the later
    # ones may still stand there, or under a third number.
    at = places([guid for kind, title, ids in watched.values() for guid in ids[:20]])

    def under(ids):
        return set().union(*(at.get(guid, ()) for guid in ids))

    at |= places([guid for old, (kind, title, ids) in watched.items() if old not in under(ids[:20]) for guid in ids[20:]])
    now = {old: under(ids) for old, (kind, title, ids) in watched.items()}
    keys, listed = list(watched), {}
    for i in range(0, len(keys), 200):
        try:
            some = plex("/library/metadata/" + ",".join(map(str, keys[i:i + 200])))
        except HTTPError as answer:
            if answer.code != 404:  # Plex's answer when it knows none of them
                raise
            some = []
        listed |= {int(m["ratingKey"]): m["title"] for m in some}
    # A number is another title's when its own stands elsewhere, or is nowhere and the name differs.
    other = {k for k, title in listed.items() if k not in now[k] and (now[k] or title != watched[k][1])}
    # A few are matched anew or renamed. Many mean that Plex has given the numbers out anew.
    if len(other) > max(5, len(listed) // 20):
        raise SystemExit(f"Plex has {len(other)} known numbers under other titles, as after a start "
                         "with a new database. Nothing changed.")
    same = listed.keys() - other
    sure = {old for old in same if old in now[old]}  # by its IDs, not only by its title
    for old, (kind, title, ids) in watched.items():
        new = now[old]
        # Not when it is gone or there twice. And not while the history may have another title under that number, as
        # after a start with a new Plex database: once that title has moved, the number is free.
        if old not in same and len(new) == 1 and not new <= watched.keys() - sure:
            yield kind, title, old, new.pop()


def alone(path="/config/remap.lock"):
    """Wait for a run before this one. The time on the file is when the last run that did its work had its turn."""
    # In this order: the first run creates the file. The lock is held until the script ends.
    lock, started = os.open(path, os.O_CREAT | os.O_WRONLY, 0o644), time.time()
    fcntl.flock(lock, fcntl.LOCK_EX)
    if os.fstat(lock).st_mtime > started:
        sys.exit()  # it began after this start, so it has seen every title there is
    return lock, time.time()


if __name__ == "__main__":
    if DO:
        lock, turn = alone()
    found = list(moved(sqlite3.connect("file:/config/tautulli.db?mode=ro", uri=True)))
    if DO and found:
        tautulli("backup_db")
    for n, (kind, title, old, new) in enumerate(found):
        print(f"{title}: {old} is now {new}" + ("" if DO else " (nothing changed, start with --do)"))
        if DO:
            # Tautulli skips every row it has changed since its start, unless single_update clears that memory first.
            tautulli("update_metadata_details", old_rating_key=old, new_rating_key=new, media_type=kind,
                     single_update="false" if n else "true")
    print(f"{len(found)} titles " + ("moved" if DO else "to move"))
    if DO:
        os.utime(lock, (turn, turn))

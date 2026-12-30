# watch-sync

Personal media watch sync between **Jellyfin**, **Stremio** and **Trakt**.
Pulls your library/watch state from each configured source, merges it into a
single library view, and pushes watched status between services. Trakt is used
as a read-only one-shot history import source.

## Architecture

```text
┌──────────────────────────────────────────────────────────────────────────────────────────┐
│ CLI: sync / dry-run / report / push / import-trakt / reset                               │
│ serve: PWA + Datastar SSE fragments; optional token auth; auto-sync loop                 │
└───────────────┬───────────────────────────────────────────────┬──────────────────────────┘
                │ Engine calls                                  │ UI/CLI read DB snapshots;
                ▼                                               │ Settings write settings;
┌────────────────────────────────────────────────┐  ┌──────────────────────────────────────┐
│ Engine - relays watch state, never invents it  │  │ SQLite watch-sync.db (local, WAL)    │
│ pull -> detect unwatches -> merge -> push      │  │ STATE                                │
│ baseline on first sight; skip unchanged        │  │  settings        UI-owned prefs      │
│ skip if target already watched                 │  │  library_items   merged archive      │
│ mirror fresh unwatches; retry failures         │  │  synced_items    push ledger + fps   │
│ skip items absent from target                  │  │  stremio_baseline episode dates      │
└───┬─────────────────────────────────┬──────────┘  │ CACHE (non-sync data only)           │
    │ Service interface               └─ Store ────►│  cache           metadata TTL        │
    ▼                                               │  jellyfin_posters poster snapshot    │
┌──────────────────────────────────┐                └───────────────┬──────────────────────┘
│ Jellyfin, Stremio, demo          │                                │ read/write cache
│ Pull, MarkWatched,               │                                ▼
│ WriteProgress                    │                ┌──────────────────────────────────────┐
└───┬──────────────────────────────┘                │ metadata resolver (server side)      │
    │ HTTPS                                         │ Cinemeta, TVmaze, TMDB (opt)         │
    ▼                                               │ Agregarr ratings, metahub            │
    Jellyfin REST API (self-hosted)                 │ image.tmdb.org (lazy posters)        │
    api.strem.io datastore (Stremio)                └──────────────────────────────────────┘

Trakt export ZIP --importTraktZip--> library_items (trakt_* only, offline, never pushed)
```

### Design notes

- **Cache:** `cache(kind, key, payload, fetched_at)` holds `meta` (15d static
  details), `rating` (24h IMDb rating), and `tmdbposter` (15d poster URL,
  lazy). Fresh → use; stale/miss → fetch + store; fetch error → stale fallback.
  Prewarm is single-flight, paced, TTL-filtered, and batches ratings ≤100 ids
  per request. `-no-cache` always refetches. Watch state/presence is never
  cached.
- **Poster chain:** Jellyfin image → Stremio poster → metahub → lazy TMDB →
  placeholder.
- **Why this shape:** local-first — one binary + one SQLite DB, no config files
  or queue; services own watch history and the app only relays it, so no
  backfill and no re-stamping loops; Trakt is import-only, avoiding
  VIP/OAuth/tokens/rate limits and staying offline + idempotent; metadata is
  UI-only and cacheable, so sync never depends on it and ≤15d stale is fine;
  Stremio stores series-level state, so episode dates are reconstructed
  forward-only.

# Why does this exist?

Well `Trakt` began limiting their developer `API` access to free users (non-VIP).

It started with locking API keys to a [single application](https://web.archive.org/web/20260722041853/https://forums.trakt.tv/t/you-have-used-all-your-community-app-connections/117676/2).

Then the hostility graduated to [no API access](https://github.com/trakt/trakt-api/discussions/898) to non-VIP users.

Trakt shut down the door to `free` users. After holding my `watch history` for so `many years`, it was time to pony up for a VIP subscription and `encourage` this behavior or hit the `export button`, get a `zip` of `all my data` and `cobble up` something to keep the show running.

Option 2 sounded tempting now that the age of `AI-assisted development` is upon us. I could create a `personal software` of my choosing.

How `hard` could it be to `self-host` my `scrobbled watch history` for `movies and tv shows` from `Stremio and Jellyfin?` ... the two platforms I mainly use for watching my `ISO` media.

This project exists because I accepted the `above challenge`.

Also because I was `curious` to learn what [Datastar](https://github.com/starfederation/datastar) could do for this `web app`.

App has a feature to do a `one-time import` of `Trakt exported data` and will `continuously` `scrobble/sync watch history` from `Jellyfin and/or Stremio` so now all my `watch history` also lives in a `sqlite` database I control. If `Trakt, Stremio or even "Jellyfin"(in quotes) disappears`, I still have all my `watch history` backed up somewhere.

Anyway enough yapping....

App `works` and I have the scars to prove it (got `some` of my Stremio data `corrupted` while `testing app/integration`, luckily it was not `critical` metadata and `restoring` it was not difficult).

## Screenshots

<details>
<summary>Show / hide screenshots</summary>

### Homepage
<img src="screenshots/homepage.png" alt="Homepage" width="100%" />

### Items
<img src="screenshots/items.png" alt="Items" width="100%" />

### Item card
<img src="screenshots/item-card.png" alt="Item card" width="100%" />

### Episodes view
<img src="screenshots/episodes-view.png" alt="Episodes view" width="100%" />

### Actions
<img src="screenshots/actions.png" alt="Actions" width="100%" />

### Settings
<img src="screenshots/settings.png" alt="Settings" width="100%" />

</details>


### Usage

```
Usage:
  watch-sync sync          pull all sources, run enabled auto-push (forward-only)
  watch-sync dry-run       show pending changes only
  watch-sync report        emit the merged watch/collection report
  watch-sync import-trakt -file <zip>   one-shot Trakt ZIP history import
  watch-sync push <from> <to> [--mirror]   manual push (--mirror is destructive)
  watch-sync serve         start the local PWA web UI (config surface)
  watch-sync reset         clear synced_items + library_items (keeps settings)

Flags:  -db <path>   sqlite database (default: $WATCH_SYNC_DB or ./watch-sync.db)
        -dev         use seeded demo services and an ephemeral in-memory database
                     (ignores -db and WATCH_SYNC_DB; real credentials/data untouched)
        -file <zip>  Trakt data-export ZIP (import-trakt)
```

The easiest way to configure the services is the local web UI:

```sh
./watch-sync serve          # opens http://127.0.0.1:7331
```

Open **Settings** in the UI and fill in the values below. Everything is stored
locally in the sqlite database (`watch-sync.db`); nothing leaves your machine
except the API calls the configured services make.

---

## Jellyfin

Needed for the Jellyfin side of the sync. Requires **admin** access to your
Jellyfin server.

### Fields

| Setting            | Required | Notes                                             |
| ------------------ | -------- | ------------------------------------------------- |
| `jellyfin.url`     | yes      | e.g. `http://192.168.1.50:8096` or `https://jf.example.com` |
| `jellyfin.api_key` | yes      | Admin dashboard → **API Keys** → **New API Key**  |
| `jellyfin.user_id` | no       | Blank = auto-resolved via the API key             |

### How to get an API key

1. Log in to your Jellyfin server web UI as an **admin** account.
2. Open the menu (hamburger icon) and go to **Dashboard**.
3. Open **API Keys** (scroll down / search in the sidebar if you don't see it).
4. Click **New API Key**, give it a name (e.g. `watch-sync`), and confirm.
5. The key is generated and displayed — **copy it right away**, it is only shown
   once. If you lose it, delete it and generate a new one.

### Notes

- The key is sent to your server as the `Authorization: MediaBrowser Token="…"` header. It is a full
  admin credential, so keep it out of shared configs and logs.
- `user_id` is optional: if left blank, watch-sync resolves it automatically
  via the `/Users` list (single-user servers auto-resolve). Fill it in only if you want a specific user.
- For remote servers, use `https://` — the same value you type into the
  Jellyfin apps.

Docs: https://jellyfin.org/docs/ · API reference: https://api.jellyfin.org/

---

## Stremio

Stremio has no public "developer API key" — instead the official client uses a
session **authKey** for your account. That is the value watch-sync needs.

### Fields

| Setting           | Required | Notes                                          |
| ----------------- | -------- | ---------------------------------------------- |
| `stremio.auth_key`| yes      | Session key, extracted from the Stremio web app |

### How to get the authKey

**Easiest (web app):**

1. Open https://web.stremio.com/ in a browser and sign in with your account.
2. Press **F12** (or right-click → *Inspect*) to open the developer console.
3. Paste and run:

   ```js
   JSON.parse(localStorage.getItem("profile")).authKey
   ```

4. Copy the output string into the `stremio.auth_key` setting.

If the console warns *"Don't paste code into the DevTools Console"*, type
`allow pasting` first, press Enter, then run the snippet again.

### Notes

- The authKey is effectively **full access to your Stremio account** (library,
  add-ons, profile). Treat it like a password — never paste it into third-party
  sites or share it.
- The key can **rotate / expire**. If watch-sync starts returning an
  authentication error, refresh https://web.stremio.com/ (re-login) and grab a
  fresh key.
- watch-sync talks to the official `https://api.strem.io` datastore API
  (`datastoreGet` / `datastorePut`) that the Stremio clients themselves use.

### Series episode dates

Stremio stores a series as one record: a watched bitmask (which episodes) plus
a single series-level `lastWatched` — there are no per-episode timestamps.
watch-sync recovers per-episode dates **forward-only** by diffing consecutive
pulls (newly-watched episodes get the `lastWatched` of the sweep where they
appeared; a rewatch of an already-watched episode is detected from the series
`lastWatched` advancing together with `state.video_id`, and re-stamps that
episode); episodes already watched when the feature starts keep one shared
date because Stremio never stored anything better. Dates are approximations —
from normal playback they're ~the completion time, from a manual mark the
episode's release date. See `schema.md` → `stremio_baseline`.

---

## Trakt

Optional and **read-only**: it imports your watched history into the library
view (`import-trakt` / the *Import Trakt history* button). Trakt is never a
push target. No API keys or OAuth are needed — watch-sync reads a **data export
ZIP** that Trakt generates for you.

### Step 1 — Export your Trakt data

1. Sign in at https://trakt.tv/ .
2. Go to **Settings → Your Data** (https://app.trakt.tv/settings/data).
3. Click **Export now**. Trakt builds a ZIP of JSON files (watch history,
   ratings, watchlist, etc.).
4. Download the ZIP. The export is regenerable at most once per day.

### Step 2 — Import it

Either upload the ZIP in the web UI (**Actions → Import Trakt history**), or
from the CLI:

```sh
./watch-sync import-trakt -file trakt-export.zip
```

### Notes

- The import is **one-shot and additive**: it reads only the watched-history
  files in the ZIP (`watched-history-N.json` / `watched-movies-N.json`,
  also tolerating the `history-*` / `watched_history` naming some exports use)
  and upserts movies + per-episode watches into the library keyed by IMDb id,
  stamped as "watched on Trakt". Show-level `watched-shows.json` records are
  never used without per-episode metadata — a show only imports through its
  episodes. Re-importing the same ZIP is a no-op; re-importing a fresh export
  after a rewatch updates the watch date. Items with no IMDb id are skipped.
- Ratings, watchlist, collection, lists, `watched-playback.json` (paused state,
  no watch time), and `hidden-progress-*.json` are ignored.
- Imported items stay in the library view even if Jellyfin/Stremio never had
  them, marked with Trakt provenance.
- There is no live Trakt integration, no access token (they expire after 7
  days), no rate limits, and nothing is ever pushed to Trakt.

Docs: https://docs.trakt.tv/ · Data export: https://app.trakt.tv/settings/data

---

## Optional — TMDB

Not one of the three required integrations, but available in **Settings**:
a TMDB API key (`tmdb.api_key`) fills in creator / trailer / details when
Cinemeta and TVmaze have nothing. Get one free at https://www.themoviedb.org/settings/api
(create an account → *API* → *Request an API key*).

---

## Quick start

```sh
# Build (or use the prebuilt ./watch-sync binary)
go build -o watch-sync .

# Configure services in the web UI, then:
./watch-sync sync          # pull + push in one shot
./watch-sync dry-run       # preview without writing
./watch-sync import-trakt -file trakt-export.zip  # one-time history import
```

To try it without real credentials, run any command with `-dev` — it uses
seeded demo services and a fresh in-memory database. The configured database is
never opened, so real data is untouched and demo changes disappear on exit.

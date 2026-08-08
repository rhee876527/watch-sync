# watch-sync

Personal media watch sync between **Jellyfin**, **Stremio** and **Trakt**.
Pulls your library/watch state from each configured source, merges it into a
single library view, and pushes watched status between services. Trakt is used
as a read-only one-shot history import source.

```
Usage:
  watch-sync sync          pull all sources, run enabled auto-push (forward-only)
  watch-sync dry-run       show pending changes only
  watch-sync report        emit the merged watch/collection report
  watch-sync import-trakt  one-shot Trakt history import
  watch-sync push <from> <to> [--mirror]   manual push (--mirror is destructive)
  watch-sync serve         start the local PWA web UI (config surface)
  watch-sync reset         clear synced_items + library_items (keeps settings)

Flags:  -db <path>   sqlite database (default: $WATCH_SYNC_DB or ./watch-sync.db)
        -dev         use seeded demo services (no real credentials needed)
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

- The key is sent to your server as the `X-Emby-Token` header. It is a full
  admin credential, so keep it out of shared configs and logs.
- `user_id` is optional: if left blank, watch-sync resolves it automatically
  with the API key (`/Users/Me`). Fill it in only if you want a specific user.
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
appeared); episodes already watched when the feature starts keep one shared
date because Stremio never stored anything better. Dates are approximations —
from normal playback they're ~the completion time, from a manual mark the
episode's release date. See `schema.md` → `stremio_baseline`.

---

## Trakt

Optional and **read-only**: it imports your watched history into the library
view (`import-trakt` / the *Import Trakt history* button). Trakt is never a
push target. You need a Trakt **Client ID** and an OAuth **access token**.

### Fields

| Setting                | Required | Notes                                        |
| ---------------------- | -------- | -------------------------------------------- |
| `trakt.client_id`      | yes      | From your Trakt API application              |
| `trakt.access_token`   | yes      | From the OAuth device flow (see below)       |

### Step 1 — Create a Trakt API app (get the Client ID)

1. Sign in at https://trakt.tv/ .
2. Go to **Settings → Your API Apps** (https://app.trakt.tv/settings/apps/api).
3. Click the **+ New Application** button.
4. Fill in the form:
   - **Name**: e.g. `watch-sync`
   - **Redirect URI**: for a personal CLI tool use `urn:ietf:wg:oauth:2.0:oob`
     (out-of-band), or `http://localhost`. The URI is case-sensitive and must
     match exactly what you use during the OAuth exchange below.
5. Submit. The app page shows your **Client ID** (and Client Secret). Copy the
   **Client ID** into `trakt.client_id`. watch-sync does not need the secret.

> **Note (August 2026):** Trakt temporarily paused registration of *new* API
> apps for free accounts to curb API abuse; existing apps keep working and
> access is expected to return. If the "new app" page errors out, this is the
> reason — not a problem with watch-sync.

### Step 2 — Get an access token (OAuth device flow)

The token is per-account and lets watch-sync read *your* history. Use the
device flow from a terminal:

1. Start the flow (replace `YOUR_CLIENT_ID`):

   ```sh
   curl -X POST https://api.trakt.tv/oauth/device/code \
     -H "Content-Type: application/json" \
     -d '{"client_id":"YOUR_CLIENT_ID"}'
   ```

2. The JSON reply contains `user_code`, `verification_url`, `device_code`,
   `interval` and `expires_in`.

3. Visit `verification_url` in a browser, enter the `user_code`, and approve
   the app.

4. Poll until authorized (repeat at `interval` seconds; the code expires after
   `expires_in`):

   ```sh
   curl -X POST https://api.trakt.tv/oauth/device/token \
     -H "Content-Type: application/json" \
     -d '{"client_id":"YOUR_CLIENT_ID","client_secret":"YOUR_CLIENT_SECRET","device_code":"DEVICE_CODE"}'
   ```

5. On success you get `access_token`, `refresh_token` and `expires_in`.

Paste the `access_token` into `trakt.access_token`.

### Notes

- An access token is valid for **7 days** and is then revoked. Keep the
  `refresh_token`: you can mint a new access token without re-authorizing:

  ```sh
  curl -X POST https://api.trakt.tv/oauth/token \
    -H "Content-Type: application/json" \
    -d '{"client_id":"YOUR_CLIENT_ID","client_secret":"YOUR_CLIENT_SECRET","refresh_token":"REFRESH_TOKEN","grant_type":"refresh_token"}'
  ```

- watch-sync reads the `/sync/watched/movies` and `/sync/watched/shows`
  endpoints (2-page limited, 1000 calls / 5 min budget). It caches
  `last_updated_at` so repeated imports only pick up new items.
- Rate limits return HTTP 429 with a `Retry-After` header, which watch-sync
  honors automatically.

Docs: https://docs.trakt.tv/ · Create an app: https://app.trakt.tv/settings/apps/api/new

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
./watch-sync import-trakt  # one-time history import
```

To try it without real credentials, run any command with `-dev` — it uses
seeded demo services.

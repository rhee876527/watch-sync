package main

// Fragment templates. All fragments are inner-HTML patches (see serve.go):
// the shell owns the outer <section> elements.
const fragTemplates = `
{{define "dashboard"}}
<div class="grid">
  <div class="stat"><div class="n">{{.Counts.pending}}</div><div class="l">pending</div></div>
  <div class="stat"><div class="n">{{.Counts.synced}}</div><div class="l">synced</div></div>
  <div class="stat"><div class="n">{{.Counts.failed}}</div><div class="l">failed</div></div>
  <div class="stat"><div class="n">{{.Counts.skipped}}</div><div class="l">skipped</div></div>
</div>

<div class="card">
  <h2>Services</h2>
  {{range .Services}}
  <div class="row" style="margin-bottom:.4rem">
    <strong>{{.Service}}</strong>
    <span class="badge {{if .OK}}ok{{else}}err{{end}}">{{if .OK}}● ok{{else}}✗ {{.Msg}}{{end}}</span>
    <span class="muted">auto-push {{if .Push}}on{{else}}off{{end}}</span>
  </div>
  {{else}}
  <p class="hint">No services configured. Configure Jellyfin and/or Stremio in Settings.</p>
  {{end}}
</div>

<p class="hint">Last run: {{if .LastRun}}{{.LastRun}}{{else}}never{{end}} · auto-sync only propagates future scrobbles</p>
{{end}}

{{define "items"}}
<div class="filters">
  <select data-bind="status" data-on:change="@get('/partials/items')">
    <option value="">status: all</option>
    <option value="pending">status: pending</option>
    <option value="synced">status: synced</option>
    <option value="failed">status: failed</option>
    <option value="skipped">status: skipped</option>
  </select>
  <select data-bind="type" data-on:change="@get('/partials/items')">
    <option value="">type: all</option>
    <option value="movie">type: movie</option>
    <option value="series">type: series</option>
    <option value="episode">type: episode</option>
  </select>
  <input type="text" data-bind="query" placeholder="search title…"
    data-on:input__debounce.300ms="@get('/partials/items')" data-on:change="@get('/partials/items')">
</div>
<table>
  <thead><tr>
    <th></th><th>Title</th><th>Type</th><th>Jellyfin</th><th>Stremio</th><th>Trakt</th><th>Ledger</th>
  </tr></thead>
  <tbody>
  {{range .Rows}}
  <tr class="clickable" data-on:click="$detail = true; $detailKey = '{{.Key}}'; @get('/partials/detail?key=' + encodeURIComponent($detailKey))">
    <td>{{if .PosterURL}}<img class="poster" src="{{.PosterURL}}" loading="lazy" alt="">{{else}}<span class="poster"></span>{{end}}</td>
    <td>
      <div class="item-title">{{.Title}} {{if .Season}}<span class="muted">S{{.Season}}E{{.Episode}}</span>{{end}}</div>
      <div class="item-meta">
        {{if .Year}}<span class="badge">{{.Year}}</span>{{end}}
        {{if .Rating}}<span class="badge gold">★ {{.Rating}}</span>{{end}}
        {{if .Genres}}<span class="muted small">{{.Genres}}</span>{{end}}
      </div>
    </td>
    <td>{{.Type}}</td>
    <td>{{srcCell .InJellyfin}}</td>
    <td>{{srcCell .InStremio}}</td>
    <td>{{srcCell .OnTrakt}}</td>
    <td>{{if .LastError}}<span class="badge err">✗ {{.LastError}}</span>{{else}}{{if .LastResolution}}{{.LastResolution}}{{else}}<span class="muted">pending</span>{{end}}{{end}}</td>
  </tr>
  {{else}}
  <tr><td colspan="7" class="hint">No items.</td></tr>
  {{end}}
  </tbody>
</table>
<p class="hint">Tip: click any row for rich metadata.</p>
{{end}}

{{define "detail"}}
<div class="modal-card" data-on:click__stop="">
  <button class="modal-close" data-on:click="$detail = false" aria-label="Close">×</button>
  <div class="meta-hero">
    <div class="meta-backdrop" {{if .Meta.Background}}style="background-image:url('{{.Meta.Background}}')"{{end}}></div>
    <img class="meta-poster" src="{{if .Meta.Poster}}{{.Meta.Poster}}{{else}}{{.Row.PosterURL}}{{end}}" alt="{{.Row.Title}}">
    <div class="meta-head">
      <div class="meta-kicker">{{if .HasMeta}}{{.Meta.Type}}{{else}}{{.Row.Type}}{{end}}{{if .Row.Season}} · S{{.Row.Season}}E{{.Row.Episode}}{{end}}</div>
      <h2>{{.Row.Title}}</h2>
      <div class="meta-badges">
        {{if .Meta.ReleaseInfo}}<span class="badge">{{.Meta.ReleaseInfo}}</span>{{end}}
        {{if .Meta.ImdbRating}}<span class="badge gold">★ {{.Meta.ImdbRating}}</span>{{end}}
        {{if .Meta.Runtime}}<span class="badge">{{.Meta.Runtime}}</span>{{end}}
        {{range .Meta.Genres}}<span class="badge">{{.}}</span>{{end}}
      </div>
    </div>
  </div>
  {{if .HasMeta}}
    {{if .Meta.Description}}<p class="meta-desc">{{.Meta.Description}}</p>{{end}}
    {{if .Meta.Cast}}<p class="meta-line"><strong>Cast:</strong> {{join .Meta.Cast ", "}}</p>{{end}}
    {{if .Meta.Director}}<p class="meta-line"><strong>Director:</strong> {{join .Meta.Director ", "}}</p>{{end}}
  {{else}}
    <p class="meta-desc muted">Metadata unavailable (Cinemeta unreachable or not found).</p>
  {{end}}
  <div class="card" style="margin-top:1rem">
    <h3>Sync state</h3>
    <div class="row srcrow">
      <span>Jellyfin</span>{{srcCell .Row.InJellyfin}}
      <span>Stremio</span>{{srcCell .Row.InStremio}}
      <span>Trakt</span>{{srcCell .Row.OnTrakt}}
    </div>
    <div class="row" style="margin-top:.4rem">
      <span class="muted">Watched: {{if .Row.Watched}}yes{{else}}no{{end}}{{if and .Row.Watched (not .Row.WatchedAt.IsZero)}} · {{.Row.WatchedAt | shortTime}}{{end}}</span>
    </div>
    {{if .Row.LastError}}<div class="line err">✗ {{.Row.LastError}}</div>{{end}}
  </div>
  <div class="row" style="margin-top:1rem">
    <button class="primary" data-on:click="$detail = false">Close</button>
  </div>
</div>
{{end}}

{{define "actions"}}
{{if .BothConfigured}}
<div class="card">
  <h2>Manual push</h2>
  <p class="hint">Force pushes source state regardless of timestamps. Mirror is destructive — it makes the target fully match the library, including unwatching.</p>
  <div class="row">
    <button data-on:click="$direction = 'jellyfin->stremio'; $mode = 'force_monotonic'; @post('/actions/push')" data-indicator:busy>Jellyfin → Stremio · watched/progress</button>
    <button data-on:click="$direction = 'stremio->jellyfin'; $mode = 'force_monotonic'; @post('/actions/push')" data-indicator:busy>Stremio → Jellyfin · watched/progress</button>
  </div>
  <div class="row" style="margin-top:.5rem">
    <button class="danger" data-on:click="$showMirror = !$showMirror">Mirror (destructive)…</button>
  </div>
  <div data-show="$showMirror">
    <div class="warn-box">Mirror overwrites the target to fully match the library, <strong>including unwatching</strong> items. Type <code>OVERWRITE</code> to confirm.</div>
    <div class="row" style="margin-top:.5rem">
      <input type="text" data-bind="confirmed" placeholder="type OVERWRITE">
      <button class="danger" data-on:click="$direction = 'jellyfin->stremio'; $mode = 'mirror'; @post('/actions/push')" data-indicator:busy>Mirror Jellyfin → Stremio</button>
      <button class="danger" data-on:click="$direction = 'stremio->jellyfin'; $mode = 'mirror'; @post('/actions/push')" data-indicator:busy>Mirror Stremio → Jellyfin</button>
    </div>
  </div>
  <span id="push-spinner" class="spinner" data-show="$busy"></span>
</div>
{{end}}

<div class="card">
  <h2>Trakt</h2>
  <p class="hint">One-shot read-only import of watched history into the library view.</p>
  <button data-on:click="@post('/actions/import-trakt')" data-indicator:busy>Import Trakt history</button>
  <span id="trakt-spinner" class="spinner" data-show="$busy"></span>
</div>
{{end}}

{{define "settings"}}
<form data-signals='{{.SigJSON}}' data-on:submit__prevent="@post('/settings/save')">
  <div class="card">
    <h2>Jellyfin</h2>
    <label class="field"><span>URL</span><input type="url" data-bind="jellyfin.url" placeholder="http://localhost:8096"></label>
    <label class="field"><span>API key</span><input type="password" data-bind="jellyfin.api_key"></label>
    <label class="field"><span>User id (blank = auto-resolve)</span><input type="text" data-bind="jellyfin.user_id"></label>
    <label class="switch"><input type="checkbox" data-bind="jellyfin.push"> <span>auto-push to Jellyfin</span></label>
  </div>

  <div class="card">
    <h2>Stremio</h2>
    <label class="field"><span>authKey (paste from Stremio profile, or login)</span><input type="password" data-bind="stremio.auth_key"></label>
    <label class="switch"><input type="checkbox" data-bind="stremio.push"> <span>auto-push to Stremio</span></label>
  </div>

  <div class="card">
    <h2>Trakt (optional, read-only)</h2>
    <label class="field"><span>client_id</span><input type="text" data-bind="trakt.client_id"></label>
    <label class="field"><span>access_token</span><input type="password" data-bind="trakt.access_token"></label>
  </div>

  <div class="card">
    <h2>Sync</h2>
    <label class="switch"><input type="checkbox" data-bind="sync_progress"> <span>sync resume progress</span></label>
    <label class="field"><span>Auto-sync interval (seconds, 0 = off)</span><input type="number" min="0" data-bind="interval"></label>
    <p class="hint">Auto-sync only propagates future scrobbles (PRD §7).</p>
  </div>

  <div class="card">
    <h2>Appearance</h2>
    <select data-bind="theme">
      <option value="system">system</option>
      <option value="light">light</option>
      <option value="dark">dark</option>
    </select>
  </div>

  <div class="card">
    <h2>Security</h2>
    <label class="field"><span>UI token (blank = none; required for shared hosts)</span><input type="password" data-bind="token"></label>
  </div>

  <div class="row">
    <button class="primary" type="submit" data-indicator:busy>Save settings</button>
    <span id="settings-spinner" class="spinner" data-show="$busy"></span>
    {{if .Msg}}<span class="badge {{if .OK}}ok{{else}}err{{end}}">{{.Msg}}</span>{{end}}
  </div>
</form>
{{end}}

{{define "logs"}}
<div class="card">
  <h2>Last run</h2>
  <div class="log-lines">
  {{range .Lines}}
  <div class="line {{lineClass .}}">{{.}}</div>
  {{end}}
  </div>
</div>
{{end}}

{{define "actionsLog"}}
<div class="card">
  <h2>Run result</h2>
  <div class="log-lines">
  {{range .Lines}}
  <div class="line {{lineClass .}}">{{.}}</div>
  {{end}}
  <div class="line okc">✓ pulled={{.Pulled}} pushed={{.Pushed}} skipped={{.Skipped}} failed={{.Failed}} in {{.Duration}}</div>
  </div>
</div>
{{end}}
`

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
    {{if .HasPush}}<span class="muted">auto-push {{if .Push}}on{{else}}off{{end}}</span>{{end}}
  </div>
  {{else}}
  <p class="hint">No services configured. Configure Jellyfin and/or Stremio in Settings.</p>
  {{end}}
</div>

<p class="hint">Last run: {{if .LastRun}}<time data-local-time datetime="{{.LastRun}}">{{.LastRun}}</time>{{else}}never{{end}} · syncs only write changes that happened after the first sync</p>
{{end}}

{{define "items"}}
  {{range .Rows}}
  {{if .IsGroup}}
  {{$pid := .Row.ProviderID}}
  <tr class="clickable ep-group" data-on:click="$detail = true; if ($detailLoaded !== 'g:{{$pid}}') { $detailLoaded = 'g:{{$pid}}'; $detailLoading = true; @get('/partials/detail?provider=' + encodeURIComponent('{{$pid}}')); } else { @get('/partials/live?provider=' + encodeURIComponent('{{$pid}}')); }">
    <td>
      <span class="ep-toggle" data-on:click__stop="$open['{{$pid}}'] = !$open['{{$pid}}']" data-class:open="$open['{{$pid}}']">▸</span>
      {{if .Row.PosterURL}}<img class="poster" src="{{.Row.PosterURL}}" {{if $fb := optFallback .Row.PosterURL (posterFallback .Row)}}data-fb="{{$fb}}"{{end}} loading="lazy" alt="">{{else}}<span class="poster"></span>{{end}}
    </td>
    <td>
      <div class="item-title">{{.Row.Title}}</div>
      <div class="item-meta">
        <span class="badge">{{.Count}} episodes</span>
        {{if .Row.Year}}<span class="badge">{{.Row.Year}}</span>{{end}}
        {{if .Row.Rating}}<span class="badge gold">★ {{.Row.Rating}}</span>{{end}}
        {{if .Row.Genres}}<span class="muted small">{{.Row.Genres}}</span>{{end}}
        {{if gt .WatchedCount 0}}<span class="badge ok">{{.WatchedCount}}/{{.Count}} watched</span>{{end}}
      </div>
    </td>
    <td>{{typeIcon "series"}}</td>
  </tr>
  {{range .Episodes}}
  <tr class="clickable ep" data-show="$open['{{$pid}}']" data-on:click="$detail = true; if ($detailLoaded !== '{{.Key}}') { $detailLoaded = '{{.Key}}'; $detailLoading = true; @get('/partials/detail?key=' + encodeURIComponent('{{.Key}}')); } else { @get('/partials/live?key=' + encodeURIComponent('{{.Key}}')); }">
    <td><span class="poster"></span></td>
    <td>
      <div class="item-title{{if not .Watched}} dim{{end}}">{{if .Season}}S{{.Season}}E{{.Episode}}{{end}}{{if and .Season .Title}} · {{.Title}}{{end}}</div>
    </td>
    <td>{{typeIcon "episode"}}</td>
  </tr>
  {{end}}
  {{else}}
  <tr class="clickable" data-on:click="$detail = true; if ($detailLoaded !== '{{.Row.Key}}') { $detailLoaded = '{{.Row.Key}}'; $detailLoading = true; @get('/partials/detail?key=' + encodeURIComponent('{{.Row.Key}}')); } else { @get('/partials/live?key=' + encodeURIComponent('{{.Row.Key}}')); }">{{template "itemCells" .Row}}</tr>
  {{end}}
  {{else}}
  <tr><td colspan="3" class="hint">No items.</td></tr>
  {{end}}
{{end}}

{{define "itemsPager"}}
{{if .Total}}
<div class="pager">
  {{if gt .TotalPages 1}}
  <button class="pager-btn" data-on:click="$page = 1; @get('/partials/items')" {{if le .Page 1}}disabled{{end}} aria-label="first page">«</button>
  <button class="pager-btn" data-on:click="$page = {{.Prev}}; @get('/partials/items')" {{if le .Page 1}}disabled{{end}} aria-label="previous page">‹</button>
  {{end}}
  <span class="pager-info">{{if gt .TotalPages 1}}Page {{.Page}} of {{.TotalPages}} · {{end}}{{.Start}}–{{.End}} of {{.Total}}</span>
  {{if gt .TotalPages 1}}
  <button class="pager-btn" data-on:click="$page = {{.Next}}; @get('/partials/items')" {{if ge .Page .TotalPages}}disabled{{end}} aria-label="next page">›</button>
  <button class="pager-btn" data-on:click="$page = {{.TotalPages}}; @get('/partials/items')" {{if ge .Page .TotalPages}}disabled{{end}} aria-label="last page">»</button>
  {{end}}
</div>
{{end}}
{{end}}

{{define "itemCells"}}
    <td>{{if .PosterURL}}<img class="poster" src="{{.PosterURL}}" {{if $fb := optFallback .PosterURL (posterFallback .)}}data-fb="{{$fb}}"{{end}} loading="lazy" alt="">{{else}}<span class="poster"></span>{{end}}</td>
    <td>
      <div class="item-title">{{.Title}} {{if .Season}}<span class="muted">S{{.Season}}E{{.Episode}}</span>{{end}}</div>
      <div class="item-meta">
        {{if .Year}}<span class="badge">{{.Year}}</span>{{end}}
        {{if .Rating}}<span class="badge gold">★ {{.Rating}}</span>{{end}}
        {{if .Genres}}<span class="muted small">{{.Genres}}</span>{{end}}
      </div>
    </td>
    <td>{{typeIcon .Type}}</td>
{{end}}

{{define "detail"}}
<div class="modal-card" data-on:click__stop="0">
  <button class="modal-close" data-on:click="$detail = false" aria-label="Close">×</button>
  <div class="meta-hero">
    {{$bsrc := .Meta.Background}}{{if not $bsrc}}{{$bsrc = metahubBackground .Row.ProviderID}}{{end}}
    <img class="meta-backdrop" src="{{$bsrc}}" {{if $fb := optFallback $bsrc (metahubBackground .Row.ProviderID)}}data-fb="{{$fb}}"{{end}} alt="" loading="lazy">
    {{$psrc := .Meta.Poster}}{{if not $psrc}}{{if .Row.PosterURL}}{{$psrc = .Row.PosterURL}}{{else}}{{$psrc = metahubPoster .Row.ProviderID}}{{end}}{{end}}
    <img class="meta-poster" src="{{$psrc}}" {{if $fb := optFallback $psrc (posterFallback .Row)}}data-fb="{{$fb}}"{{end}} alt="{{.Row.Title}}">
    <div class="meta-head">
      {{if and .Row.Season (not .IsGroup)}}<div class="meta-kicker">S{{.Row.Season}}E{{.Row.Episode}}</div>{{end}}
      <h2>{{.Row.Title}}</h2>
      <div class="meta-badges">
        {{if .Meta.ReleaseInfo}}<span class="badge">{{.Meta.ReleaseInfo}}</span>{{end}}
        <span id="detail-rating" class="badge gold">{{if .Meta.ImdbRating}}★ {{.Meta.ImdbRating}}{{end}}</span>
        {{if eq .Row.Type "movie"}}{{if .Meta.Runtime}}<span class="badge">{{.Meta.Runtime}}</span>{{end}}{{end}}
        {{if and (eq .Row.Type "episode") (not .IsGroup)}}{{if .EpisodeRuntime}}<span class="badge">{{.EpisodeRuntime}}</span>{{end}}{{if .EpisodeAired}}<span class="badge">Aired {{.EpisodeAired}}</span>{{end}}{{end}}
        {{range .Meta.Genres}}<span class="badge">{{.}}</span>{{end}}
      </div>
      <div class="meta-links">
        <a class="btn-link" href="https://www.imdb.com/title/{{.Row.ProviderID}}/" target="_blank" rel="noopener">IMDb</a>
        {{if .Meta.TrailerURL}}<a class="btn-link" href="{{.Meta.TrailerURL}}" target="_blank" rel="noopener">▶ Trailer</a>{{end}}
      </div>
    </div>
  </div>
  {{if .HasEpisodeSynopsis}}
    <p class="meta-kicker">Episode{{if and .Row.Season .Row.Episode}} · S{{.Row.Season}}E{{.Row.Episode}}{{end}}</p>
    <h3 class="ep-title">{{if .EpisodeTitle}}{{.EpisodeTitle}}{{else}}Episode{{end}}</h3>
    <p class="meta-desc">{{.EpisodeSynopsis}}</p>
  {{else}}
    {{if .HasMeta}}
      {{if .Meta.Description}}<p class="meta-desc">{{.Meta.Description}}</p>{{end}}
      {{if .Meta.Cast}}<p class="meta-line"><strong>Cast:</strong> {{join .Meta.Cast ", "}}</p>{{end}}
      {{if .Meta.Director}}<p class="meta-line"><strong>Director:</strong> {{join .Meta.Director ", "}}</p>{{end}}
      {{if .Meta.Creator}}<p class="meta-line"><strong>Created by:</strong> {{join .Meta.Creator ", "}}</p>{{end}}
    {{else}}
      <p class="meta-desc muted">Metadata unavailable (Cinemeta unreachable or not found).</p>
    {{end}}
  {{end}}
  {{template "detailSync" .}}
  <div class="row" style="margin-top:1rem">
    <button class="primary" data-on:click="$detail = false">Close</button>
  </div>
</div>
{{end}}

{{define "detailRating"}}
<span id="detail-rating" class="badge gold">{{if .Meta.ImdbRating}}★ {{.Meta.ImdbRating}}{{end}}</span>
{{end}}

{{define "detailSync"}}
<div id="detail-sync">
  <div class="card" style="margin-top:1rem">
    <h3>Sync state</h3>
    <div class="row srcrow">
      <span>Jellyfin</span>{{srcCell .Row.InJellyfin}}
      <span>Stremio</span>{{srcCell .Row.InStremio}}
      <span>Trakt</span>{{srcCell .Row.OnTrakt}}
    </div>
    <div class="row" style="margin-top:.4rem">
      {{if .IsGroup}}
      <span class="muted">Watched: {{.GroupWatched}}/{{.GroupCount}} episodes{{if and (gt .GroupWatched 0) (not .Row.LastPlayedAt.IsZero)}} · last <time data-local-time datetime="{{.Row.LastPlayedAt | timeStr}}">{{.Row.LastPlayedAt | shortTime}}</time>{{end}}</span>
      {{else}}
      <span class="muted">Watched: {{if .Row.Watched}}yes{{else}}no{{end}}{{if and .Row.Watched (not .Row.WatchedAt.IsZero)}} · <time data-local-time datetime="{{.Row.WatchedAt | timeStr}}">{{.Row.WatchedAt | shortTime}}</time>{{end}}</span>
      {{end}}
    </div>
    {{if .Row.LastError}}<div class="line err">✗ {{.Row.LastError}}</div>{{end}}
  </div>
</div>
{{end}}

{{define "actions"}}
<div class="card">
  <h2>Manual sync</h2>
  <p class="hint">Runs the full cycle now: reads each service's library, then writes changes back to any service whose auto-push is on. Dry run previews the cycle without changing anything.</p>
  {{if .AnyService}}
  <div class="row">
    <button class="primary" data-on:click="@post('/actions/sync')" data-indicator:syncBusy>Sync now</button>
    <button data-on:click="@post('/actions/dry-run')" data-indicator:syncBusy>Dry run</button>
    <span id="sync-spinner" class="spinner" data-show="$syncBusy"></span>
  </div>
  {{else}}
  <p class="hint">No services configured yet. Connect Jellyfin and/or Stremio in <a href="#" data-on:click="$tab = 'settings'">Settings</a> to start syncing.</p>
  {{end}}
  {{if .Missing}}<p class="hint missing">{{.Missing}}</p>{{end}}
</div>

<div class="card">
  <h2>Auto-push</h2>
  <p class="hint">When on, every sync — manual or auto — will automatically write this service's changes back to it. Off means syncs only read from this service.</p>
  <div class="row">
    {{if .JFConfigured}}
    <button data-on:click="$target = 'jellyfin'; @post('/actions/toggle-push')" data-indicator:pushBusy>Push to Jellyfin: {{if .JFPush}}on{{else}}off{{end}}</button>
    {{end}}
    {{if .STConfigured}}
    <button data-on:click="$target = 'stremio'; @post('/actions/toggle-push')" data-indicator:pushBusy>Push to Stremio: {{if .STPush}}on{{else}}off{{end}}</button>
    {{end}}
    {{if not .AnyService}}<p class="hint">No services configured to push to.</p>{{end}}
  </div>
</div>

{{if .BothConfigured}}
<div class="card">
  <h2>Manual push</h2>
  <p class="hint">Force pushes source state regardless of timestamps. Mirror is destructive — it makes the target fully match the library, including unwatching.</p>
  <div class="row">
    <button data-on:click="$direction = 'jellyfin->stremio'; $mode = 'force_monotonic'; @post('/actions/push')" data-indicator:pushBusy>Jellyfin → Stremio · watched/progress</button>
    <button data-on:click="$direction = 'stremio->jellyfin'; $mode = 'force_monotonic'; @post('/actions/push')" data-indicator:pushBusy>Stremio → Jellyfin · watched/progress</button>
  </div>
  <div class="row" style="margin-top:.5rem">
    <button class="danger" data-on:click="$showMirror = !$showMirror">Mirror (destructive)…</button>
  </div>
  <div data-show="$showMirror">
    <div class="warn-box">Mirror overwrites the target to fully match the library, <strong>including unwatching</strong> items. Type <code>OVERWRITE</code> to confirm.</div>
    <div class="row" style="margin-top:.5rem">
      <input type="text" data-bind="confirmed" placeholder="type OVERWRITE">
      <button class="danger" data-on:click="$direction = 'jellyfin->stremio'; $mode = 'mirror'; @post('/actions/push')" data-indicator:pushBusy>Mirror Jellyfin → Stremio</button>
      <button class="danger" data-on:click="$direction = 'stremio->jellyfin'; $mode = 'mirror'; @post('/actions/push')" data-indicator:pushBusy>Mirror Stremio → Jellyfin</button>
    </div>
  </div>
</div>
{{else if .AnyService}}
<div class="card">
  <h2>Manual push</h2>
  <p class="hint">Configure both Jellyfin and Stremio to push between them.</p>
</div>
{{end}}

<div class="card">
  <h2>Trakt</h2>
  <p class="hint">One-shot read-only import of watched history. Export your data once at trakt.tv → Settings → Data → <strong>Export now</strong> (a ZIP, generated at most once per day), then import it here.</p>
  <form data-on:submit__prevent="@post('/actions/import-trakt', {contentType: 'form'})" enctype="multipart/form-data">
    <input type="file" name="trakt_export" accept=".zip,application/zip" required>
    <button data-indicator:traktBusy>Import Trakt history</button>
    <span id="trakt-spinner" class="spinner" data-show="$traktBusy"></span>
  </form>
</div>
{{end}}

{{define "settings"}}
<form data-on:submit__prevent="@post('/settings/save')">
  <div class="card">
    <h2>Jellyfin</h2>
    <label class="field"><span>URL</span><input type="url" data-bind="jellyfin.url" placeholder="http://localhost:8096"></label>
    <label class="field"><span>API key</span><input type="password" data-bind="jellyfin.api_key"></label>
    <label class="field"><span>User id (blank = auto-resolve)</span><input type="text" data-bind="jellyfin.user_id"></label>
    <label class="switch"><input type="checkbox" data-bind="jellyfin.push"> <span>Push to Jellyfin</span></label>
  </div>

  <div class="card">
    <h2>Stremio</h2>
    <label class="field"><span>authKey (paste from Stremio profile, or login)</span><input type="password" data-bind="stremio.auth_key"></label>
    <label class="switch"><input type="checkbox" data-bind="stremio.push"> <span>Push to Stremio</span></label>
  </div>

  <div class="card">
    <h2>Trakt (optional, read-only)</h2>
    <p class="hint">No keys to configure. Import your watched history on the Actions tab using the export ZIP from trakt.tv → Settings → Data → Export now.</p>
  </div>

  <div class="card">
    <h2>TMDB (optional metadata fallback)</h2>
    <label class="field"><span>API key</span><input type="password" data-bind="tmdb.api_key"></label>
    <p class="hint">Fills creator/trailer/details when Cinemeta and TVmaze have none. Blank = disabled.</p>
  </div>

  <div class="card">
    <h2>Sync</h2>
    <label class="switch"><input type="checkbox" data-bind="sync_progress"> <span>sync resume progress</span></label>
    <label class="field"><span>Auto-sync interval (seconds, 0 = off)</span><input type="number" min="0" data-bind="interval"></label>
    <p class="hint">How often the full cycle runs automatically. On each run, services with auto-push on also get their changes written back.</p>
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
    <button class="primary" type="submit" data-indicator:settingsBusy>Save settings</button>
    <span id="settings-spinner" class="spinner" data-show="$settingsBusy"></span>
    <span id="settings-status">{{template "settingsStatus" .}}</span>
  </div>
</form>
{{end}}

{{define "settingsStatus"}}{{if .Msg}}<span class="badge {{if .OK}}ok{{else}}err{{end}}">{{.Msg}}</span>{{end}}{{end}}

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

{{define "actionResult"}}
<div class="card">
  <div class="row" style="justify-content:space-between;align-items:center">
    <h2 style="margin:0">{{.Title}}</h2>
    <button data-on:click="$showActionResult = false" aria-label="Close result">Close</button>
  </div>
  {{if .Warning}}<div class="warn-box" style="margin-top:.6rem">{{.Warning}}</div>{{end}}
  {{if or .Lines .Run}}
  <div class="log-lines" style="margin-top:.6rem">
  {{range .Lines}}
  <div class="line {{lineClass .}}">{{.}}</div>
  {{end}}
  {{with .Run}}
  {{range .Lines}}
  <div class="line {{lineClass .}}">{{.}}</div>
  {{end}}
  <div class="line okc">✓ pulled={{.Pulled}} {{if .DryRun}}would-push={{len .PushedList}}{{else}}pushed={{.Pushed}}{{end}} skipped={{.Skipped}} failed={{.Failed}} in {{.Duration}}</div>
  {{end}}
  </div>
  {{end}}
</div>
{{end}}
`

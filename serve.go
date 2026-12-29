package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
	"github.com/starfederation/datastar-go/datastar"
)

//go:embed static
var staticEmbed embed.FS

// metadataPace spaces out background metadata fetches during a one-off
// backfill (~3 requests/s), conservative against the public sources' limits.
const metadataPace = 300 * time.Millisecond

// defaultInterval is the auto-sync cadence (seconds) when no interval is set,
// and the value used when auto-sync is toggled back on.
const defaultInterval = 300 // 5 min

// staticFS is rooted at the embedded static/ dir, so asset paths like
// /app.css resolve directly (the shell references root-relative paths).
var staticFS = mustSub(staticEmbed, "static")

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

// jellyfinClient returns the configured Jellyfin client (nil when not wired up
// or running under a fake service, e.g. -dev demo mode). It backs the
// episode-synopsis chain's server-side Overview lookup.
func (s *Server) jellyfinClient() *Jellyfin {
	c, ok := s.eng.Client("jellyfin")
	if !ok {
		return nil
	}
	jf, _ := c.(*Jellyfin)
	return jf
}

// rebasePoster swaps a stale Jellyfin poster for the URL the last pull reported
// (a Jellyfin item id 404s once the item leaves the library, so a stored URL
// from an earlier pull goes dead). The edit is render-time only — the DB keeps
// its copy and the pull keeps refreshing the snapshot. Unchanged before the
// first successful Jellyfin pull and for posters not hosted on the library.
func (s *Server) rebasePoster(r *LibraryRow) {
	if r.PosterURL == "" {
		return
	}
	posters, pulled := s.store.JellyfinPosters()
	if !pulled {
		return
	}
	if fresh, ok := posters[r.Item.Key()]; ok {
		if fresh != "" && fresh != r.PosterURL {
			r.PosterURL = fresh
		}
		return
	}
	// Deleted from the Jellyfin library: fall back to the deterministic
	// metahub artwork for the (series) IMDb id, with the lazy TMDB image
	// endpoint as the tier behind it (reached only if metahub fails).
	r.PosterURL = metahubPoster(r.ProviderID)
	r.FallbackPoster = "/poster/tmdb?imdb=" + url.QueryEscape(r.ProviderID)
}

// ensurePoster guarantees every rendered row carries artwork: a row whose
// stored poster_url is empty gets the deterministic metahub URL for its
// (IMDb) id, with the lazy TMDB image endpoint as the tier behind it (reached
// only if metahub fails). Render-time only — the DB keeps its own copy, which
// the pull-side backfill and the startup migration also keep populated.
func (s *Server) ensurePoster(r *LibraryRow) {
	if r.PosterURL != "" {
		return
	}
	r.PosterURL = metahubPoster(r.ProviderID)
	r.FallbackPoster = "/poster/tmdb?imdb=" + url.QueryEscape(r.ProviderID)
}

type Server struct {
	store *Store
	eng   *Engine
	tmpl  *template.Template
	token string
	// dev marks the -dev demo server: the Trakt import handler falls back to
	// seeded demo history when no export file is uploaded, so the flow stays
	// exercisable without real credentials.
	dev bool
	// runMu serializes engine runs (UI actions vs the auto-sync ticker) so
	// two runs can never interleave on the single sqlite connection.
	runMu sync.Mutex
	// prewarmMu + prewarming single-flight the metadata prewarm: at most one
	// background prewarm runs at a time, and overlapping triggers are dropped.
	prewarmMu  sync.Mutex
	prewarming bool
	// authMu guards the login brute-force state below: per-IP failure
	// timestamps inside the current window, plus ban expiries.
	authMu sync.Mutex
	// failures holds recent wrong-token timestamps per client IP, pruned to
	// loginFailWindow on every write. bans maps client IP → unban time.
	failures map[string][]time.Time
	bans     map[string]time.Time
}

func NewServer(st *Store, dev bool) *Server {
	configureTMDB(st)
	eng := &Engine{Store: st}
	eng.Services = func(s *Store) func(string) (Service, bool) {
		return makeClientFunc(s, dev)
	}
	return &Server{store: st, eng: eng, tmpl: parseTemplates(), dev: dev,
		failures: map[string][]time.Time{}, bans: map[string]time.Time{}}
}

// configureTMDB opts the TMDB metadata fallback in/out from the settings-stored
// key. A TMDB_KEY env var (or .env file) takes precedence for keyless CLI
// setups; otherwise the settings table drives it. An empty or absent key leaves
// TMDB disabled; the metadata chain then treats it as an absent source rather
// than an error.
func configureTMDB(st *Store) {
	_ = godotenv.Load() // loads ./.env when present; never overrides existing env
	if k := os.Getenv("TMDB_KEY"); k != "" {
		SetTMDBKey(k)
		return
	}
	if v, ok, _ := st.GetSetting("tmdb.api_key"); ok {
		var k string
		if json.Unmarshal(v, &k) == nil {
			SetTMDBKey(k)
		}
	}
}

func parseTemplates() *template.Template {
	t := template.New("fragments").Funcs(template.FuncMap{
		"lineClass":         lineClass,
		"srcCell":           srcCell,
		"join":              strings.Join,
		"shortTime":         shortTime,
		"timeStr":           timeStr,
		"metahubPoster":     metahubPoster,
		"metahubBackground": metahubBackground,
		"optFallback":       optFallback,
		"posterFallback":    posterFallback,
		"typeIcon":          typeIcon,
	})
	return template.Must(t.Parse(fragTemplates))
}

// typeIcon renders a dim inline SVG for a media type value — movie / series /
// episode — used across the items table and detail modal kicker. Text is
// replaced by a subtle, muted glyph; the readable name lives in the SVG
// <title> for tooltips and screen readers.
func typeIcon(t any) template.HTML {
	s, ok := t.(string)
	if !ok {
		if m, ok := t.(MediaType); ok {
			s = string(m)
		} else {
			s = fmt.Sprint(t)
		}
	}
	var label, inner string
	switch s {
	case string(Movie):
		label, inner = "Movie",
			`<rect x="2" y="2" width="20" height="20" rx="2.18" ry="2.18"/><line x1="7" y1="2" x2="7" y2="22"/><line x1="17" y1="2" x2="17" y2="22"/><line x1="2" y1="12" x2="22" y2="12"/><line x1="2" y1="7" x2="7" y2="7"/><line x1="2" y1="17" x2="7" y2="17"/><line x1="17" y1="17" x2="22" y2="17"/><line x1="17" y1="7" x2="22" y2="7"/>`
	case string(Series):
		label, inner = "Series",
			`<rect x="2" y="7" width="20" height="15" rx="2" ry="2"/><polyline points="17 2 12 7 7 2"/>`
	case string(Episode):
		label, inner = "Episode",
			`<circle cx="12" cy="12" r="10"/><polygon points="10 8 16 12 10 16 10 8"/>`
	default:
		return ""
	}
	return template.HTML(`<svg class="type-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" role="img" aria-label="` + label + `"><title>` + label + `</title>` + inner + `</svg>`)
}

func shortTime(v any) string {
	switch t := v.(type) {
	case time.Time:
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format("2006-01-02 15:04")
	case string:
		tt, err := time.Parse(time.RFC3339, t)
		if err != nil {
			return t
		}
		return tt.UTC().Format("2006-01-02 15:04")
	}
	return ""
}

// prepareServer opens the store and builds the server without starting any
// background work. Keeping this separate from runServe lets tests exercise the
// exact store-selection path used by the command.
func prepareServer(dbPath string, dev bool) (*Server, *Store, error) {
	st, err := openStore(dbPath, dev)
	if err != nil {
		return nil, nil, err
	}
	sv := NewServer(st, dev)
	sv.loadToken()
	return sv, st, nil
}

func runServe(dbPath, addr string, dev bool) {
	sv, st, err := prepareServer(dbPath, dev)
	if err != nil {
		log.Fatalf("%v", err)
	}
	defer st.Close()

	if dev {
		fmt.Println("demo mode (-dev): using seeded fake Jellyfin/Stremio/Trakt data and an in-memory database; real services and data are ignored")
	}

	if dev {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			// Smart-batch ratings first (one agregarr request per ≤100 titles),
			// then per-item static metadata; the same prewarm path real runs use.
			sv.prewarm(ctx, demoItems())
		}()
	}
	// One-shot backfill so existing library rows get their metadata without
	// waiting for a detail view. Fresh entries are skipped (TTL), so this is
	// a no-op once the cache is warm.
	go sv.prewarmLibrary()
	go autoSyncLoop(sv)

	mux := http.NewServeMux()
	mux.Handle("GET /app.css", http.FileServer(http.FS(staticFS)))
	mux.Handle("GET /datastar.js", http.FileServer(http.FS(staticFS)))
	mux.Handle("GET /manifest.json", http.FileServer(http.FS(staticFS)))
	mux.Handle("GET /sw.js", http.FileServer(http.FS(staticFS)))
	mux.Handle("GET /icon.svg", http.FileServer(http.FS(staticFS)))
	mux.HandleFunc("GET /logout", sv.logout)
	mux.HandleFunc("GET /login", sv.showLogin)
	mux.HandleFunc("POST /login", sv.login)

	// tokenAuth wraps every non-static route. The shell itself never checks
	// auth: callers without valid credentials never make it past this
	// middleware — browsers get the login page, everything else gets
	// 401 + WWW-Authenticate.
	authedMux := http.NewServeMux()
	authedMux.HandleFunc("GET /", sv.shell)
	authedMux.HandleFunc("GET /partials/dashboard", sv.partialDashboard)
	authedMux.HandleFunc("GET /partials/items", sv.partialItems)
	authedMux.HandleFunc("GET /partials/actions", sv.partialActions)
	authedMux.HandleFunc("GET /partials/settings", sv.partialSettings)
	authedMux.HandleFunc("GET /partials/logs", sv.partialLogs)
	authedMux.HandleFunc("GET /partials/detail", sv.partialDetail)
	authedMux.HandleFunc("GET /partials/live", sv.partialLive)
	authedMux.HandleFunc("GET /poster/tmdb", sv.tmdbPosterFallback)
	authedMux.HandleFunc("POST /actions/sync", sv.runSync)
	authedMux.HandleFunc("POST /actions/dry-run", sv.runDryRun)
	authedMux.HandleFunc("POST /actions/push", sv.runPush)
	authedMux.HandleFunc("POST /actions/toggle-push", sv.togglePush)
	authedMux.HandleFunc("POST /actions/import-trakt", sv.runTraktImport)
	authedMux.HandleFunc("POST /settings/save", sv.saveSettings)
	mux.Handle("/", sv.tokenAuth(authedMux))

	fmt.Printf("watch-sync serve: http://%s\n", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

const (
	sessionCookie = "watch-sync-session"
	tokenHeader   = "X-Watch-Sync-Token"
	// sessionTTL is the session lifetime: ~3 months. It slides — every
	// request presenting the valid session cookie re-issues it for another
	// full TTL (see tokenAuth), so an active user never ages out.
	sessionTTL = 90 * 24 * time.Hour
)

// Login brute-force guard: more than loginFailLimit wrong tokens from one IP
// inside loginFailWindow bans that IP for loginBanTTL. The IP is keyed by the
// X-Forwarded-For header (first entry) with RemoteAddr as fallback —
// deliberately no trusted-proxy list (kept simple per operator request), so
// deploy behind a proxy that sets/appends XFF rather than exposing the port.
const (
	loginFailLimit  = 3
	loginFailWindow = 60 * time.Second
	loginBanTTL     = 48 * time.Hour
)

// clientIP returns the caller's IP: the leftmost X-Forwarded-For entry when
// present, otherwise the RemoteAddr host. XFF is trusted at face value.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if ip, _, _ := strings.Cut(xff, ","); ip != "" {
			return strings.TrimSpace(ip)
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// loginBanned reports whether ip is currently banned, purging expired bans
// and pruning the failure window as a side effect.
func (s *Server) loginBanned(ip string) bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	return s.loginBannedLocked(ip, time.Now())
}

func (s *Server) loginBannedLocked(ip string, now time.Time) bool {
	if until, ok := s.bans[ip]; ok {
		if now.Before(until) {
			return true
		}
		delete(s.bans, ip)
	}
	if kept := s.recentFailuresLocked(ip, now); len(kept) == 0 {
		delete(s.failures, ip)
	} else {
		s.failures[ip] = kept
	}
	return false
}

func (s *Server) recentFailuresLocked(ip string, now time.Time) []time.Time {
	kept := s.failures[ip][:0]
	for _, t := range s.failures[ip] {
		if now.Sub(t) < loginFailWindow {
			kept = append(kept, t)
		}
	}
	return kept
}

// recordLoginFailure logs one wrong token for ip. It returns true when this
// failure trips the ban (more than loginFailLimit inside loginFailWindow).
func (s *Server) recordLoginFailure(ip string) bool {
	now := time.Now()
	s.authMu.Lock()
	defer s.authMu.Unlock()
	kept := append(s.recentFailuresLocked(ip, now), now)
	if len(kept) > loginFailLimit {
		s.bans[ip] = now.Add(loginBanTTL)
		delete(s.failures, ip)
		return true
	}
	s.failures[ip] = kept
	return false
}

// clearLoginFailures drops the failure history for ip after a successful
// login, so fat-fingered attempts don't linger toward a future ban.
func (s *Server) clearLoginFailures(ip string) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	delete(s.failures, ip)
}

// banExpiry returns the remaining ban time for ip (0 when not banned).
func (s *Server) banExpiry(ip string) time.Duration {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if until, ok := s.bans[ip]; ok {
		if d := time.Until(until); d > 0 {
			return d
		}
		delete(s.bans, ip)
	}
	return 0
}

func bannedResponse(w http.ResponseWriter, retryAfter time.Duration) {
	w.Header().Set("Cache-Control", "no-store")
	if retryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(retryAfter.Seconds())))
	}
	http.Error(w, "too many login attempts — try again later", http.StatusTooManyRequests)
}

func (s *Server) loadToken() {
	if v, ok, _ := s.store.GetSetting("token"); ok {
		_ = json.Unmarshal(v, &s.token)
	}
}

// requestToken is the UI token guard for shared hosts (frontend.md §Security).
// Accepted order: HTTP header, query string, session cookie. The query and
// header forms let the server stay usable from a plain curl/browser tab
// without the login dance; the cookie form is what the login page sets so a
// shared-host deployment doesn't leak the token into URLs/referrers/history.
func (s *Server) requestToken(r *http.Request) string {
	if t := r.Header.Get(tokenHeader); t != "" {
		return t
	}
	if t := r.URL.Query().Get("token"); t != "" {
		return t
	}
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

func (s *Server) tokenSet() bool { return s.token != "" }

// tokenAuth is the outer guard for every protected route. Assets (css/js/svg/
// manifest/sw.js) and the login flow itself are excluded by the caller — the
// mux routes below are registered via authedMux.
func (s *Server) tokenAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token == "" {
			next.ServeHTTP(w, r)
			return
		}
		// Banned IPs get no surface at all — not even the login form — so a
		// brute-forcer can't keep probing partials/actions for oracle timing.
		if ip := clientIP(r); s.loginBanned(ip) {
			bannedResponse(w, s.banExpiry(ip))
			return
		}
		if s.requestToken(r) != s.token {
			s.requireAuth(w, r)
			return
		}
		// Sliding renewal: presenting the valid session cookie counts as
		// logging in again, so push the expiry out another full TTL. Only
		// cookie sessions renew — header/query callers (curl, scripts) never
		// get a cookie minted behind their back, and a stale cookie alongside
		// a valid query/header is left alone. Set before delegating so the
		// header lands even if the inner handler streams (SSE).
		if c, err := r.Cookie(sessionCookie); err == nil && c.Value == s.token {
			setSessionCookie(w, s.token)
		}
		next.ServeHTTP(w, r)
	})
}

// requireAuth handles unauthenticated access. GET requests with a textual
// Accept render the login page (HTTP 401 so proxies/tools don't cache the
// credentials prompt as a soft-200); anything else gets 401 + WWW-Authenticate.
func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && htmlAccept(r.Header.Get("Accept")) {
		s.renderLogin(w, http.StatusUnauthorized, "")
		return
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="watch-sync"`)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

func htmlAccept(h string) bool {
	if h == "" {
		return true
	}
	return strings.Contains(strings.ToLower(h), "text/html")
}

// showLogin is GET /login: a direct visit. Already-authed (or token-unset)
// browsers bounce straight to the shell; everyone else gets a fresh (200)
// login form. The 401 status is reserved for the requireAuth gate and failed
// attempts so those responses are never mistaken for cacheable content.
func (s *Server) showLogin(w http.ResponseWriter, r *http.Request) {
	if !s.tokenSet() || s.requestToken(r) == s.token {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderLogin(w, http.StatusOK, "")
}

// login is POST /login. It accepts the token via form field, query param, or
// X-Watch-Sync-Token header. On success it sets the session cookie and
// redirects to "/"; on failure it re-renders the login page (401) with a hint.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.tokenSet() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	tok := r.Header.Get(tokenHeader)
	if tok == "" {
		tok = r.URL.Query().Get("token")
	}
	if tok == "" {
		_ = r.ParseForm()
		tok = r.Form.Get("token")
	}
	ip := clientIP(r)
	if s.loginBanned(ip) {
		bannedResponse(w, s.banExpiry(ip))
		return
	}
	if tok != "" && tok == s.token {
		s.clearLoginFailures(ip)
		setSessionCookie(w, tok)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	// Wrong (or empty) token counts toward the brute-force ban. The attempt
	// that trips the ban answers 429 right away instead of the login form.
	if s.recordLoginFailure(ip) {
		bannedResponse(w, loginBanTTL)
		return
	}
	s.renderLogin(w, http.StatusUnauthorized, "Wrong token — try again.")
}

func setSessionCookie(w http.ResponseWriter, tok string) {
	// HttpOnly: JS (and the inline shell scripts) can never read the token
	// back out; the browser attaches it to same-origin requests on its own,
	// which is exactly what the Datastar fragment fetches need. SameSite=Lax
	// keeps cross-site form posts from riding the session. Secure stays false
	// because the server binds 127.0.0.1 (frontend.md §Stack); terminate TLS
	// in front for shared-host exposure.
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    tok,
		Path:     "/",
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   false,
	})
}

// logout clears the session cookie. Kept GET so a plain <a> in the nav
// suffices; logout is intentionally not idempotency-guarded.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	clearSessionCookie(w)
	if s.token == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	// Re-render the login page so the user lands somewhere coherent.
	s.requireAuth(w, r)
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/",
		MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// noStoreCache stamps every response that might contain per-user data (the
// shell, login page, settings fragments) with Cache-Control: no-store so
// shared-host deployments and browser history/CSP proxies never hold a
// plaintext token snapshot. Static assets and SSE fragments stay cacheable.
func noStoreCache(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

// ---- shell ----

func (s *Server) shell(w http.ResponseWriter, r *http.Request) {
	// Auth is enforced by the outer tokenAuth middleware (see runServe). The
	// shell itself just renders: callers arriving without valid credentials
	// never make it past tokenAuth.requireAuth.
	noStoreCache(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	body, _ := fs.ReadFile(staticFS, "index.html")
	t := template.Must(template.New("index").Parse(string(body)))
	_ = t.Execute(w, nil)
}

func (s *Server) renderLogin(w http.ResponseWriter, status int, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	body, _ := fs.ReadFile(staticFS, "login.html")
	t := template.Must(template.New("login").Parse(string(body)))
	w.WriteHeader(status)
	_ = t.Execute(w, map[string]string{"Err": errMsg})
}

// ---- helpers ----

// patch replaces the inner HTML of #id with frag (inner mode keeps the
// section's data-show/attributes intact).
func (s *Server) patch(w http.ResponseWriter, r *http.Request, id, frag string) {
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#"+id))
}

func (s *Server) render(frag string, data any) (string, error) {
	var b strings.Builder
	if err := s.tmpl.ExecuteTemplate(&b, frag, data); err != nil {
		return "", err
	}
	return b.String(), nil
}

type healthStatus struct {
	Service string
	OK      bool
	Msg     string
	Push    bool
	// HasPush gates the auto-push badge: only push-capable services (Jellyfin,
	// Stremio) render it. Metadata-only and read-only sources (TMDB)
	// show status without an auto-push label.
	HasPush bool
}

func (s *Server) health() []healthStatus {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	settings, _ := s.store.AllSettings()
	var out []healthStatus
	for _, name := range []string{"jellyfin", "stremio"} {
		c, ok := s.eng.Client(name)
		if !ok {
			continue
		}
		hs := healthStatus{Service: name, Push: pushEnabled(settings, name), HasPush: true}
		if h, ok := c.(interface{ Health(context.Context) error }); ok {
			if err := h.Health(ctx); err != nil {
				hs.OK, hs.Msg = false, err.Error()
			} else {
				hs.OK, hs.Msg = true, "ok"
			}
		} else {
			hs.OK, hs.Msg = true, "configured"
		}
		out = append(out, hs)
	}
	// TMDB isn't a push service; it's a metadata fallback, surfaced here so the
	// settings view confirms the key is wired.
	tmdb := healthStatus{Service: "tmdb", Msg: "metadata fallback"}
	if tmdbKey() != "" {
		tmdb.OK = true
		tmdb.Msg = "configured"
	}
	out = append(out, tmdb)
	return out
}

func pushEnabled(settings map[string]json.RawMessage, name string) bool {
	var push bool
	if v, ok := settings[name+".push"]; ok && string(v) != "" {
		_ = unmarshal(v, &push)
	} else {
		push = true
	}
	return push
}

// ---- dashboard ----

type dashData struct {
	Counts   map[string]int
	Services []healthStatus
	LastRun  string
	AutoJf   bool
	AutoSt   bool
}

func (s *Server) partialDashboard(w http.ResponseWriter, r *http.Request) {
	fragID := "dashboard"
	counts := s.counts()
	services := s.health()
	lastRun := ""
	if v, ok, _ := s.store.GetSetting("_last_run"); ok {
		var lr struct {
			StartedAt string
		}
		_ = json.Unmarshal(v, &lr)
		lastRun = lr.StartedAt
	}
	settings, _ := s.store.AllSettings()
	frag, err := s.render("dashboard", dashData{
		Counts: counts, Services: services, LastRun: lastRun,
		AutoJf: pushEnabled(settings, "jellyfin"), AutoSt: pushEnabled(settings, "stremio"),
	})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.patch(w, r, fragID, frag)
}

func (s *Server) counts() map[string]int {
	out := map[string]int{"pending": 0, "synced": 0, "failed": 0, "skipped": 0}
	rows, err := s.store.ListLibrary("", "", "")
	if err != nil {
		return out
	}
	for _, st := range []string{"pending", "synced", "failed", "skipped"} {
		filtered, err := s.store.ListLibrary(st, "", "")
		if err == nil {
			out[st] = len(filtered)
		}
	}
	_ = rows
	return out
}

// ---- items ----

type itemsData struct {
	Rows   []displayRow
	Status string
	Type   string
	Query  string
	// Pagination (10 rows per page). Prev/Next are pre-clamped page numbers so
	// the template never issues an out-of-range request.
	Page       int
	TotalPages int
	Total      int
	Start      int
	End        int
	Prev       int
	Next       int
}

// pageSize is the Items view page size (rows per page).
const pageSize = 10

type detailData struct {
	Row     LibraryRow
	Meta    CinMeta
	Key     string
	HasMeta bool
	// IsGroup marks a series-level modal (all episodes of a provider id
	// collapsed): the S/E kicker is dropped and the watched line reports the
	// group aggregate instead of a single episode.
	IsGroup      bool
	GroupCount   int
	GroupWatched int
	// EpisodeTitle/Synopsis/Runtime/Aired carry the resolved single-episode
	// title, synopsis, runtime, and air date (metadata.go
	// resolveEpisodeSynopsis). HasEpisodeSynopsis gates the episode-first
	// description block in the detail modal.
	EpisodeTitle       string
	EpisodeSynopsis    string
	EpisodeRuntime     string
	EpisodeAired       string
	HasEpisodeSynopsis bool
}

// autoSyncLoop runs eng.Run every `interval` seconds when the setting is > 0
// (0 = off). It re-reads the setting each cycle so changes apply live.
func autoSyncLoop(s *Server) {
	for {
		iv, err := readInterval(s.store)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if iv <= 0 {
			time.Sleep(2 * time.Second)
			continue
		}
		time.Sleep(time.Duration(iv) * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		s.runMu.Lock()
		res := s.eng.Run(ctx, false)
		s.runMu.Unlock()
		_ = s.persistRun(res)
		// Newly pulled rows may lack metadata; hydrate them in the background.
		s.prewarmLibrary()
		cancel()
	}
}

// prewarm enriches the metadata caches for a set of items: ratings first via
// the smart-batched prewarmRatings (one agregarr request per ≤100 titles),
// then per-item static metadata through the Cinemeta → TVmaze → TMDB chain.
// It is single-flight — a prewarm already in progress causes the call to be a
// no-op — and only touches items whose caches are stale or missing (TTL in
// cache.go), so steady-state triggers are cheap. Fetches are paced so a
// one-off backfill stays well under the public sources' rate limits; the 429s
// that still slip through are retried with backoff by doWithRetry.
func (s *Server) prewarm(ctx context.Context, items []Item) {
	s.prewarmMu.Lock()
	if s.prewarming {
		s.prewarmMu.Unlock()
		return
	}
	s.prewarming = true
	s.prewarmMu.Unlock()
	defer func() {
		s.prewarmMu.Lock()
		s.prewarming = false
		s.prewarmMu.Unlock()
	}()

	s.store.prewarmRatings(ctx, items)

	var lastFetch time.Time
	for _, it := range items {
		key := itemMetaKey(it)
		if _, t, ok, _ := s.store.GetCache(string(KindStaticMeta), key); ok && time.Since(t) < s.store.ttlFor(KindStaticMeta) {
			continue // still fresh; nothing to fetch
		}
		if d := time.Until(lastFetch.Add(metadataPace)); d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return
			}
		}
		if _, err := cachedMeta(ctx, s.store, it); err != nil {
			log.Printf("prewarm metadata %s: %v", it.Key(), err)
		}
		lastFetch = time.Now()
	}
}

// prewarmLibrary kicks off a one-shot background prewarm for every library
// row. Single-flight and TTL-filtered, so concurrent triggers collapse to one
// cheap pass and re-runs are no-ops once the cache is warm.
func (s *Server) prewarmLibrary() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		rows, err := s.store.ListLibrary("", "", "")
		if err != nil {
			log.Printf("prewarm library: %v", err)
			return
		}
		items := make([]Item, 0, len(rows))
		for _, r := range rows {
			items = append(items, r.Item)
		}
		s.prewarm(ctx, items)
	}()
}

func readInterval(st *Store) (int, error) {
	v, ok, err := st.GetSetting("interval")
	if err != nil || !ok {
		return 0, err
	}
	var n int
	if err := json.Unmarshal(v, &n); err != nil {
		return 0, err
	}
	return n, nil
}

type itemsSignals struct {
	Status string `json:"status"`
	Type   string `json:"type"`
	Query  string `json:"query"`
	Page   int    `json:"page"`
}

// itemsFragments renders the items table and pager for the given view signals.
// It is shared by the items partial and the post-sync repaint.
func (s *Server) itemsFragments(sig itemsSignals) (string, string, error) {
	rows, err := s.store.ListLibrary(sig.Status, sig.Type, sig.Query)
	if err != nil {
		return "", "", err
	}
	// Point dead Jellyfin posters at fresh artwork and guarantee artwork for
	// rows with no stored poster before forming display rows.
	for i := range rows {
		s.rebasePoster(&rows[i])
		s.ensurePoster(&rows[i])
	}
	// Collapse episodes into series rows only in the unfiltered default view;
	// any active filter shows the raw per-episode rows so it stays exact.
	display := collapseEpisodes(rows, sig.Status == "" && sig.Type == "" && sig.Query == "")
	// Enrich rows with cached Cinemeta metadata (no live fetches here — the
	// cache is primed by the detail view and, in demo mode, at startup).
	// Group members share one provider-id meta key, so the representative row
	// covers the whole group. Cache reads are batched (two bulk IN queries)
	// instead of one GetMeta+GetCache round-trip per row.
	metaKeys := make([]string, 0, len(display))
	for i := range display {
		metaKeys = append(metaKeys, itemMetaKey(display[i].Row.Item))
	}
	metaMap, ratingMap, err := s.store.BatchMeta(metaKeys)
	if err != nil {
		log.Printf("items meta batch: %v", err)
	}
	for i := range display {
		key := itemMetaKey(display[i].Row.Item)
		if m, ok := metaMap[key]; ok {
			display[i].Row.Year = m.ReleaseInfo
			display[i].Row.Genres = strings.Join(m.Genres, " · ")
			display[i].Row.Rating = m.ImdbRating
			// The group's mini-rows get each episode's own title from the
			// cached Cinemeta Videos map (same key, no extra requests). A
			// miss clears the title so the row falls back to just "SxEy".
			if display[i].IsGroup {
				for j := range display[i].Episodes {
					e := &display[i].Episodes[j]
					if e.Season == nil || e.Episode == nil {
						continue
					}
					e.Title = cinemetaEpisodeTitle(m, *e.Season, *e.Episode)
				}
			}
		}
		// Prefer the shorter-TTL rating cache when present; the static
		// blob's embedded rating is only a fallback.
		if r, ok := ratingMap[key]; ok {
			display[i].Row.Rating = r
		}
	}
	// The default /all view ranks by recent watch activity (newest first), with
	// never-played items trailing by release year — done only here so exact
	// filter views keep their title ordering and collapse still sees the
	// title-sorted input it relies on.
	if sig.Status == "" && sig.Type == "" && sig.Query == "" {
		sortByRecency(display)
	}
	// Paginate AFTER collapse/enrich so page boundaries land on display rows
	// (a collapsed series counts as one row), never mid-group.
	total := len(display)
	totalPages := (total + pageSize - 1) / pageSize
	page := sig.Page
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	prev, next := page-1, page+1
	if prev < 1 {
		prev = 1
	}
	if next > totalPages {
		next = totalPages
	}
	start, end := 0, 0
	var pageRows []displayRow
	if total > 0 {
		start = (page-1)*pageSize + 1
		lo := (page - 1) * pageSize
		hi := lo + pageSize
		if hi > total {
			hi = total
		}
		end = hi
		pageRows = display[lo:hi]
	}
	frag, err := s.render("items", itemsData{Rows: pageRows, Status: sig.Status, Type: sig.Type, Query: sig.Query,
		Page: page, TotalPages: totalPages, Total: total, Start: start, End: end, Prev: prev, Next: next})
	if err != nil {
		return "", "", err
	}
	pagerFrag, err := s.render("itemsPager", itemsData{Rows: pageRows, Status: sig.Status, Type: sig.Type, Query: sig.Query,
		Page: page, TotalPages: totalPages, Total: total, Start: start, End: end, Prev: prev, Next: next})
	if err != nil {
		return "", "", err
	}
	return frag, pagerFrag, nil
}

func (s *Server) partialItems(w http.ResponseWriter, r *http.Request) {
	var sig itemsSignals
	_ = datastar.ReadSignals(r, &sig)
	frag, pagerFrag, err := s.itemsFragments(sig)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#items-body"))
	_ = sse.PatchElements(pagerFrag, datastar.WithModeInner(), datastar.WithSelector("#items-pager"))
}

// detailDataFor resolves the library row behind a detail/live request: either
// a single item by item_key, or a whole series by provider (the collapsed
// group modal). The group path folds the episodes' presence and watch state
// into one representative row; the metadata requests stay per provider id, so
// the shared series cache entry is used unchanged.
func (s *Server) detailDataFor(r *http.Request) (detailData, bool, error) {
	return s.detailDataForParams(r.URL.Query().Get("key"), r.URL.Query().Get("provider"))
}

func (s *Server) detailDataForParams(key, provider string) (detailData, bool, error) {
	d := detailData{Key: key}
	if provider != "" {
		rows, err := s.store.LibraryRowsByProvider(provider)
		if err != nil {
			return d, false, err
		}
		if len(rows) == 0 {
			return d, false, nil
		}
		for i := range rows {
			s.rebasePoster(&rows[i])
			s.ensurePoster(&rows[i])
		}
		d.IsGroup = len(rows) > 1
		d.GroupCount = len(rows)
		d.GroupWatched = watchedCount(rows)
		d.Row = aggregateLibraryRow(rows)
		return d, true, nil
	}
	row, ok, err := s.store.GetLibrary(key)
	if err != nil {
		return d, false, err
	}
	s.rebasePoster(&row)
	s.ensurePoster(&row)
	d.Row = row
	return d, ok, nil
}

// aggregateLibraryRow folds a series' episodes into one representative row:
// any-present per source, watched if any episode is, and the latest activity
// timestamp across members. Season/Episode and the per-episode ledger fields
// are cleared so the modal renders as a clean series card.
func aggregateLibraryRow(rows []LibraryRow) LibraryRow {
	rep := rows[0]
	var last time.Time
	for _, r := range rows {
		rep.InJellyfin = rep.InJellyfin || r.InJellyfin
		rep.InStremio = rep.InStremio || r.InStremio
		rep.OnTrakt = rep.OnTrakt || r.OnTrakt
		if r.Watched {
			rep.Watched = true
		}
		if r.LastPlayedAt.After(last) {
			last = r.LastPlayedAt
		}
	}
	rep.WatchedAt, rep.LastPlayedAt = last, last
	rep.PositionMS = nil
	rep.Season, rep.Episode = nil, nil
	rep.LastResolution, rep.LastError = "", ""
	return rep
}

func watchedCount(rows []LibraryRow) int {
	n := 0
	for _, r := range rows {
		if r.Watched {
			n++
		}
	}
	return n
}

// partialDetail renders the item detail modal (rich Cinemeta metadata).
func (s *Server) partialDetail(w http.ResponseWriter, r *http.Request) {
	data, found, err := s.detailDataFor(r)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if !found {
		http.Error(w, "item not found", 404)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	meta, err := cachedMeta(ctx, s.store, data.Row.Item)
	sanitizeMeta(&meta)
	data.Meta = meta
	data.HasMeta = err == nil && meta.Name != ""
	// Resolve the single-episode's own title + synopsis for the detail modal
	// only when this is an episode card (not the group summary). The already-
	// cached Cinemeta blob (meta) is consulted first — no network in the
	// common case — with the other providers only as fallbacks for episodes
	// Cinemeta doesn't list.
	if data.Row.Type == Episode && !data.IsGroup {
		if title, syn, rt, aired, ok := resolveEpisodeSynopsis(ctx, data.Row.Item, meta, s.jellyfinClient()); ok {
			data.EpisodeTitle, data.EpisodeSynopsis, data.EpisodeRuntime, data.EpisodeAired, data.HasEpisodeSynopsis = title, syn, rt, aired, true
		}
	}
	frag, terr := s.render("detail", data)
	if terr != nil {
		http.Error(w, terr.Error(), 500)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#detail"))
	_ = sse.PatchSignals(mustJSON(map[string]any{"detailLoading": false}))
}

// detailLiveFragments renders the volatile detail regions — IMDb rating
// (24h cache) and sync state (never cached) — for the item or collapsed
// provider group. It is shared by partialLive and the post-sync repaint.
func (s *Server) detailLiveFragments(ctx context.Context, key, provider string) (string, string, bool, error) {
	data, found, err := s.detailDataForParams(key, provider)
	if err != nil {
		return "", "", false, err
	}
	if !found {
		return "", "", false, nil
	}
	meta, err := cachedMeta(ctx, s.store, data.Row.Item)
	sanitizeMeta(&meta)
	data.Meta = meta
	data.HasMeta = err == nil && meta.Name != ""
	ratingFrag, err := s.render("detailRating", data)
	if err != nil {
		return "", "", true, err
	}
	syncFrag, err := s.render("detailSync", data)
	if err != nil {
		return "", "", true, err
	}
	return ratingFrag, syncFrag, true, nil
}

// partialLive increments the already-rendered detail card: only the volatile
// regions are re-patched. The static card markup is left untouched.
func (s *Server) partialLive(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	ratingFrag, syncFrag, found, err := s.detailLiveFragments(ctx,
		r.URL.Query().Get("key"), r.URL.Query().Get("provider"))
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if !found {
		http.Error(w, "item not found", 404)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElements(ratingFrag, datastar.WithModeOuter(), datastar.WithSelector("#detail-rating"))
	_ = sse.PatchElements(syncFrag, datastar.WithModeOuter(), datastar.WithSelector("#detail-sync"))
}

// ---- actions ----

type actionsData struct {
	BothConfigured bool
	AnyService     bool
	JFConfigured   bool
	STConfigured   bool
	JFPush         bool
	STPush         bool
	Missing        string
}

// actionsData reflects which services are configured so the actions view can
// guide the operator: sync/dry-run are usable as long as any push-capable
// service is set up, and a hint points at what still needs configuring.
func (s *Server) actionsData() actionsData {
	_, jf := s.eng.Client("jellyfin")
	_, st := s.eng.Client("stremio")
	settings, _ := s.store.AllSettings()
	d := actionsData{
		BothConfigured: jf && st,
		AnyService:     jf || st,
		JFConfigured:   jf,
		STConfigured:   st,
		JFPush:         pushEnabled(settings, "jellyfin"),
		STPush:         pushEnabled(settings, "stremio"),
	}
	switch {
	case jf && !st:
		d.Missing = "Stremio not configured — add it in Settings to pull its library."
	case st && !jf:
		d.Missing = "Jellyfin not configured — add it in Settings to pull its library."
	}
	return d
}

type actionResultData struct {
	Title   string
	Lines   []string
	Run     *RunResult
	Warning string
}

func (s *Server) partialActions(w http.ResponseWriter, r *http.Request) {
	frag, err := s.render("actions", s.actionsData())
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.patch(w, r, "actions-controls", frag)
}

func (s *Server) runSync(w http.ResponseWriter, r *http.Request) {
	s.streamRun(w, r, false)
}
func (s *Server) runDryRun(w http.ResponseWriter, r *http.Request) {
	s.streamRun(w, r, true)
}

// togglePush flips the auto-push setting (jellyfin.push / stremio.push) for a
// target service, then patches the controls, dashboard, and the single
// settings signal so every view reflects the same stored value.
func (s *Server) togglePush(w http.ResponseWriter, r *http.Request) {
	var sig struct {
		Target string `json:"target"`
	}
	_ = datastar.ReadSignals(r, &sig)
	key := sig.Target + ".push"
	if sig.Target != "jellyfin" && sig.Target != "stremio" {
		http.Error(w, "bad target", 400)
		return
	}
	cur := true // default on (frontend.md)
	if v, ok, _ := s.store.GetSetting(key); ok {
		_ = json.Unmarshal(v, &cur)
	}
	next := !cur
	if err := s.store.SetSetting(key, next); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	actionsFrag, err := s.render("actions", s.actionsData())
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElements(actionsFrag, datastar.WithModeInner(), datastar.WithSelector("#actions-controls"))
	_ = sse.PatchElements(s.dashboardFrag(), datastar.WithModeInner(), datastar.WithSelector("#dashboard"))
	_ = sse.PatchSignals(mustJSON(map[string]any{sig.Target: map[string]any{"push": next}}))
}

func (s *Server) streamRun(w http.ResponseWriter, r *http.Request, dry bool) {
	var sig struct {
		Status       string `json:"status"`
		Type         string `json:"type"`
		Query        string `json:"query"`
		Page         int    `json:"page"`
		Detail       bool   `json:"detail"`
		DetailLoaded string `json:"detailLoaded"`
	}
	_ = datastar.ReadSignals(r, &sig)

	sse := datastar.NewSSE(w, r)
	_ = sse.PatchSignals(mustJSON(map[string]any{"syncBusy": true}))
	s.runMu.Lock()
	res := s.eng.RunNow(r.Context(), dry)
	s.runMu.Unlock()
	if !dry {
		_ = s.persistRun(res)
		// Hydrate metadata for any rows the pull added/updated.
		s.prewarmLibrary()
	}
	showResult := false
	if frag, err := s.render("actionResult", actionResultData{Title: "Run result", Run: res}); err == nil {
		_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#actions-result"))
		showResult = true
	} else {
		log.Printf("post-sync result: %v", err)
	}
	_ = sse.PatchElements(s.dashboardFrag(), datastar.WithModeInner(), datastar.WithSelector("#dashboard"))
	if !dry {
		if frag, pagerFrag, err := s.itemsFragments(itemsSignals{
			Status: sig.Status, Type: sig.Type, Query: sig.Query, Page: sig.Page,
		}); err == nil {
			_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#items-body"))
			_ = sse.PatchElements(pagerFrag, datastar.WithModeInner(), datastar.WithSelector("#items-pager"))
		} else {
			log.Printf("post-sync items: %v", err)
		}
		if frag, err := s.logsFrag(); err == nil {
			_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#logs"))
		} else {
			log.Printf("post-sync logs: %v", err)
		}
		// Repaint the open detail's volatile regions so a cleared (or
		// refreshed) sync error is visible without closing and reopening the
		// modal. Dry runs skip this: nothing changed, and the render path can
		// warm caches.
		if sig.Detail && sig.DetailLoaded != "" {
			key, provider := sig.DetailLoaded, ""
			if strings.HasPrefix(key, "g:") {
				provider, key = strings.TrimPrefix(key, "g:"), ""
			}
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			ratingFrag, syncFrag, found, err := s.detailLiveFragments(ctx, key, provider)
			cancel()
			switch {
			case err != nil:
				log.Printf("post-sync detail: %v", err)
			case !found:
				// Leave the modal untouched: the item may be transiently absent.
			default:
				_ = sse.PatchElements(ratingFrag, datastar.WithModeOuter(), datastar.WithSelector("#detail-rating"))
				_ = sse.PatchElements(syncFrag, datastar.WithModeOuter(), datastar.WithSelector("#detail-sync"))
			}
		}
	}
	_ = sse.PatchSignals(mustJSON(map[string]any{
		"syncBusy": false, "showActionResult": showResult, "toast": toastMsg(dry, res),
	}))
}

func toastMsg(dry bool, res *RunResult) string {
	verb := "Sync"
	if dry {
		verb = "Dry run"
	}
	extra := ""
	if list := uniqueStrings(res.PushedList); len(list) > 0 {
		shown := list
		if len(shown) > 3 {
			shown = shown[:3]
		}
		s := strings.Join(shown, ", ")
		if len(list) > 3 {
			s += fmt.Sprintf(" and %d more", len(list)-3)
		}
		extra = fmt.Sprintf(" (%s)", s)
	}
	if dry {
		return fmt.Sprintf("%s complete — pulled %d · would push %d%s", verb, res.Pulled, len(res.PushedList), extra)
	}
	return fmt.Sprintf("%s complete — pulled %d · pushed %d · skipped %d · failed %d%s",
		verb, res.Pulled, res.Pushed, res.Skipped, res.Failed, extra)
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (s *Server) runPush(w http.ResponseWriter, r *http.Request) {
	var sig struct {
		Direction string `json:"direction"`
		Mode      string `json:"mode"`
		Confirmed string `json:"confirmed"`
	}
	_ = datastar.ReadSignals(r, &sig)
	target := strings.SplitN(sig.Direction, "->", 2)
	if len(target) != 2 {
		http.Error(w, "bad direction", 400)
		return
	}
	tgt, ok := s.eng.Client(target[1])
	if !ok {
		http.Error(w, "target not configured", 400)
		return
	}
	kind := "force_monotonic"
	if sig.Mode == "mirror" {
		if sig.Confirmed != "OVERWRITE" {
			frag, err := s.render("actionResult", actionResultData{
				Title:   "Manual push",
				Warning: "Mirror requires typing OVERWRITE to confirm.",
			})
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			sse := datastar.NewSSE(w, r)
			_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#actions-result"))
			_ = sse.PatchSignals(mustJSON(map[string]any{"showActionResult": true}))
			return
		}
		kind = "mirror"
	}
	sse := datastar.NewSSE(w, r)
	res := &RunResult{StartedAt: time.Now()}
	// Manual pushes always come from the library (source of truth).
	s.runMu.Lock()
	s.eng.pushTarget(r.Context(), tgt, kind, false, res, nil)
	s.runMu.Unlock()
	_ = s.persistRun(res)
	showResult := false
	if frag, err := s.render("actionResult", actionResultData{Title: "Run result", Run: res}); err == nil {
		_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#actions-result"))
		showResult = true
	} else {
		log.Printf("post-push result: %v", err)
	}
	_ = sse.PatchElements(s.dashboardFrag(), datastar.WithModeInner(), datastar.WithSelector("#dashboard"))
	if frag, err := s.logsFrag(); err == nil {
		_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#logs"))
	} else {
		log.Printf("post-push logs: %v", err)
	}
	_ = sse.PatchSignals(mustJSON(map[string]any{
		"showActionResult": showResult, "toast": toastMsg(false, res),
	}))
}

// runTraktImport accepts the Trakt data-export ZIP (trakt.tv → Settings →
// Data → Export now) via a multipart upload and merges the watched history
// into the library. One-shot and read-only: no API keys or token involved.
// In -dev demo mode, an upload can be omitted and seeded demo history is
// imported instead so the flow stays exercisable.
func (s *Server) runTraktImport(w http.ResponseWriter, r *http.Request) {
	var msg string
	r.Body = http.MaxBytesReader(w, r.Body, 256<<20)
	file, _, err := r.FormFile("trakt_export")
	switch {
	case err == http.ErrMissingFile:
		if !s.dev {
			msg = "✗ trakt import: no export file uploaded — download the ZIP from trakt.tv → Settings → Data → Export now"
			break
		}
		n := (&demoTrakt{}).items()
		if err := s.store.UpsertLibrary("trakt", n); err != nil {
			msg = "✗ trakt merge: " + err.Error()
		} else {
			msg = fmt.Sprintf("✓ trakt import (demo): %d items", len(n))
		}
	case err != nil:
		http.Error(w, "upload error: "+err.Error(), 400)
		return
	default:
		tmp, err := os.CreateTemp("", "watch-sync-trakt-*.zip")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer os.Remove(tmp.Name())
		if _, err := io.Copy(tmp, file); err != nil {
			tmp.Close()
			http.Error(w, err.Error(), 500)
			return
		}
		if err := tmp.Close(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		n, err := importTraktZip(tmp.Name(), s.store)
		if err != nil {
			msg = "✗ trakt import: " + err.Error()
		} else {
			msg = fmt.Sprintf("✓ trakt import: %d items", n)
		}
		// Hydrate metadata for the imported rows so posters/ratings show up in
		// the Items view without opening each detail card.
		s.prewarmLibrary()
	}
	frag, err := s.render("actionResult", actionResultData{
		Title: "Trakt import",
		Lines: []string{msg},
	})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#actions-result"))
	_ = sse.PatchElements(s.dashboardFrag(), datastar.WithModeInner(), datastar.WithSelector("#dashboard"))
	_ = sse.PatchSignals(mustJSON(map[string]any{"showActionResult": true}))
}

// ---- settings ----

type settingsData struct {
	Msg string
	OK  bool
}

func (s *Server) partialSettings(w http.ResponseWriter, r *http.Request) {
	settings, _ := s.store.AllSettings()
	vals := settingsValues(settings)
	frag, err := s.render("settings", settingsData{})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchSignals(mustJSON(nestSignals(vals)))
	_ = sse.PatchElements(frag, datastar.WithModeInner(), datastar.WithSelector("#settings"))
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request) {
	var sig map[string]any
	if err := datastar.ReadSignals(r, &sig); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	sig = flattenSignals(sig)
	msg, ok := s.applySettings(sig)
	statusFrag, err := s.render("settingsStatus", settingsData{Msg: msg, OK: ok})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if !ok {
		s.patch(w, r, "settings-status", statusFrag)
		return
	}
	settings, _ := s.store.AllSettings()
	vals := settingsValues(settings)
	actionsFrag, err := s.render("actions", s.actionsData())
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchSignals(mustJSON(nestSignals(vals)))
	_ = sse.PatchElements(statusFrag, datastar.WithModeInner(), datastar.WithSelector("#settings-status"))
	_ = sse.PatchElements(actionsFrag, datastar.WithModeInner(), datastar.WithSelector("#actions-controls"))
	_ = sse.PatchElements(s.dashboardFrag(), datastar.WithModeInner(), datastar.WithSelector("#dashboard"))
}

func (s *Server) applySettings(sig map[string]any) (string, bool) {
	// Server-side validation (frontend.md §Security).
	if url, ok := str(sig["jellyfin.url"]); ok && url != "" {
		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			return "jellyfin.url must start with http:// or https://", false
		}
	}
	if v, ok := sig["interval"]; ok {
		if n, err := intVal(v); err != nil || n < 0 {
			return "interval must be a non-negative integer", false
		}
	}
	if v, ok := str(sig["theme"]); ok && v != "" {
		if v != "system" && v != "light" && v != "dark" {
			return "theme must be system, light or dark", false
		}
	}
	for _, k := range []string{"jellyfin.push", "stremio.push", "sync_progress"} {
		if v, ok := sig[k]; ok {
			if _, isB := v.(bool); !isB {
				return k + " must be true or false", false
			}
		}
	}

	for key := range sig {
		if !knownSetting(key) {
			continue
		}
		if isBoolSetting(key) {
			_ = s.store.SetSetting(key, sig[key])
			continue
		}
		if key == "interval" {
			n, _ := intVal(sig[key])
			_ = s.store.SetSetting(key, n)
			continue
		}
		_ = s.store.SetSetting(key, strOr(sig[key]))
	}
	if _, changed := sig["token"]; changed {
		s.loadToken()
	}
	if _, changed := sig["tmdb.api_key"]; changed {
		SetTMDBKey(strOr(sig["tmdb.api_key"]))
	}
	return "Saved", true
}

func str(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func strOr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func intVal(v any) (int, error) {
	switch t := v.(type) {
	case float64:
		return int(t), nil
	case string:
		var n int
		_, err := fmt.Sscanf(t, "%d", &n)
		return n, err
	case int:
		return t, nil
	}
	return 0, fmt.Errorf("not an int: %v", v)
}

func knownSetting(key string) bool {
	switch key {
	case "jellyfin.url", "jellyfin.api_key", "jellyfin.user_id", "jellyfin.push",
		"stremio.auth_key", "stremio.push",
		"tmdb.api_key", "sync_progress", "interval", "token", "theme":
		return true
	}
	return false
}

func isBoolSetting(key string) bool {
	switch key {
	case "jellyfin.push", "stremio.push", "sync_progress":
		return true
	}
	return false
}

// ---- logs ----

func (s *Server) logsFrag() (string, error) {
	lines := []string{"no runs yet"}
	if v, ok, _ := s.store.GetSetting("_last_run"); ok {
		var lr struct {
			Lines []string
		}
		_ = json.Unmarshal(v, &lr)
		lines = lines[:0]
		for _, l := range lr.Lines {
			// Older runs persisted per-item no-op lines; hide them so the log
			// stays useful until the next run overwrites the record.
			if strings.HasSuffix(l, ": unchanged") {
				continue
			}
			lines = append(lines, l)
		}
		if len(lines) == 0 {
			lines = []string{"No changes or errors in the last run."}
		}
	}
	return s.render("logs", struct{ Lines []string }{lines})
}

func (s *Server) partialLogs(w http.ResponseWriter, r *http.Request) {
	frag, err := s.logsFrag()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.patch(w, r, "logs", frag)
}

// ---- persistence helpers ----

// maxPersistLines bounds the run log stored under "_last_run": steady-state
// syncs emit ~7k per-item lines, and every page render re-reads and parses
// that blob, so persisting only the tail keeps requests cheap while the
// run summary (counts, duration, tail) stays intact.
const maxPersistLines = 500

func (s *Server) persistRun(res *RunResult) error {
	lines := res.Lines
	if len(lines) > maxPersistLines {
		lines = lines[len(lines)-maxPersistLines:]
	}
	rec := struct {
		StartedAt string
		Duration  int64
		Pulled    int
		Pushed    int
		Skipped   int
		Failed    int
		Lines     []string
	}{
		StartedAt: res.StartedAt.Format(time.RFC3339),
		Duration:  int64(res.Duration),
		Pulled:    res.Pulled, Pushed: res.Pushed,
		Skipped: res.Skipped, Failed: res.Failed,
		Lines: lines,
	}
	return s.store.SetSetting("_last_run", rec)
}

func (s *Server) dashboardFrag() string {
	out, err := s.render("dashboard", dashData{
		Counts: s.counts(), Services: s.health(),
		LastRun: lastRunTime(s.store),
		AutoJf:  pushEnabled(mustSettings(s.store), "jellyfin"),
		AutoSt:  pushEnabled(mustSettings(s.store), "stremio"),
	})
	if err != nil {
		return ""
	}
	return out
}

func mustSettings(st *Store) map[string]json.RawMessage {
	s, _ := st.AllSettings()
	return s
}

func lastRunTime(st *Store) string {
	if v, ok, _ := st.GetSetting("_last_run"); ok {
		var lr struct{ StartedAt string }
		_ = json.Unmarshal(v, &lr)
		return lr.StartedAt
	}
	return ""
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func settingsValues(settings map[string]json.RawMessage) map[string]any {
	out := map[string]any{
		"jellyfin.push": true, "stremio.push": true, "sync_progress": true,
		"interval": defaultInterval, "theme": "system", "tmdb.api_key": "",
	}
	for k, v := range settings {
		if strings.HasPrefix(k, "_") || !knownSetting(k) {
			continue
		}
		var val any
		_ = json.Unmarshal(v, &val)
		out[k] = val
	}
	return out
}

func lineClass(line string) string {
	switch {
	case strings.HasPrefix(line, "✓"):
		return "okc"
	case strings.HasPrefix(line, "✗"):
		return "er"
	default:
		return "sk"
	}
}

func srcCell(present bool) string {
	if present {
		return "✓"
	}
	return "—"
}

// optFallback returns the candidate fallback URL only when both the current
// src and the candidate are non-empty and they differ, so the client-side
// retry/step-down only carries a secondary tier when there is a distinct URL.
func optFallback(src, candidate string) string {
	if src != "" && candidate != "" && candidate != src {
		return candidate
	}
	return ""
}

// posterFallback resolves the client-side poster fallback tier for a row: the
// lazy TMDB image endpoint when a rebase set it, else the deterministic metahub
// artwork (the historical behavior). Empty when neither applies.
func posterFallback(row LibraryRow) string {
	if row.FallbackPoster != "" {
		return row.FallbackPoster
	}
	return metahubPoster(row.ProviderID)
}

// tmdbPosterFallback serves the TMDB-image fallback tier for a library poster.
// It is only reachable when the primary image (metahub) already failed, so the
// TMDB API is hit lazily here — there is no prewarm. The resulting image URL is
// cached (KindTMDbPoster, 15d) and returned as a redirect so the browser loads
// the image directly. 404 when TMDB has no poster, which lets the client's
// image loader give up gracefully.
func (s *Server) tmdbPosterFallback(w http.ResponseWriter, r *http.Request) {
	imdb := r.URL.Query().Get("imdb")
	if !strings.HasPrefix(imdb, "tt") {
		http.Error(w, "invalid imdb", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	u, err := s.store.cachedBytes(KindTMDbPoster, imdb, func() ([]byte, error) {
		url, err := tmdbPosterURL(ctx, imdb)
		if err != nil {
			return nil, err
		}
		return []byte(url), nil
	})
	if err != nil || len(u) == 0 {
		http.Error(w, "no fallback poster", http.StatusNotFound)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.Redirect(w, r, string(u), http.StatusFound)
}

// nestSignals converts flat dotted keys ("jellyfin.url") into nested objects,
// matching how Datastar v1.0.5 stores, binds and serializes signals.
func nestSignals(flat map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range flat {
		parts := strings.Split(k, ".")
		cur := out
		for _, p := range parts[:len(parts)-1] {
			nxt, ok := cur[p].(map[string]any)
			if !ok {
				nxt = map[string]any{}
				cur[p] = nxt
			}
			cur = nxt
		}
		cur[parts[len(parts)-1]] = v
	}
	return out
}

// flattenSignals is the inverse of nestSignals: the browser sends nested
// objects, but the settings API works with flat dotted keys.
func flattenSignals(nested map[string]any) map[string]any {
	out := map[string]any{}
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			key := k
			if prefix != "" {
				key = prefix + "." + k
			}
			if sub, ok := v.(map[string]any); ok {
				walk(key, sub)
			} else {
				out[key] = v
			}
		}
	}
	walk("", nested)
	return out
}

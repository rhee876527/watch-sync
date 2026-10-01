package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const testToken = "test-token-123"

// newAuthTestServer returns a Server with s.token loaded from settings.
func newAuthTestServer(t *testing.T, token string) *Server {
	t.Helper()
	st, err := OpenStore(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if token != "" {
		if err := st.SetSetting("token", token); err != nil {
			t.Fatalf("set token: %v", err)
		}
	}
	sv := NewServer(st, false)
	sv.loadToken()
	return sv
}

func authedGate(t *testing.T, sv *Server) http.Handler {
	t.Helper()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return sv.tokenAuth(inner)
}

func TestNoTokenConfiguredPassesThrough(t *testing.T) {
	sv := newAuthTestServer(t, "")
	req := httptest.NewRequest("GET", "/partials/dashboard", nil)
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("no token set: want 200, got %d", rec.Code)
	}
}

func TestUnauthenticatedBrowserGetsLoginPage(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	// Browser-like Accept header → login page, 401, no-store.
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `action="/login"`) {
		t.Fatalf("login page should contain the login form, got: %.120s", body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("login page must be no-store, got %q", cc)
	}
}

func TestUnauthenticatedAPIGets401WithChallenge(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	req := httptest.NewRequest("POST", "/actions/sync", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
	if h := rec.Header().Get("WWW-Authenticate"); !strings.Contains(h, "watch-sync") {
		t.Fatalf("want WWW-Authenticate challenge, got %q", h)
	}
}

func TestCorrectQueryTokenPasses(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	req := httptest.NewRequest("GET", "/?token="+url.QueryEscape(testToken), nil)
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct query token: want 200, got %d", rec.Code)
	}
}

func TestCorrectHeaderTokenPasses(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	req := httptest.NewRequest("GET", "/partials/items", nil)
	req.Header.Set(tokenHeader, testToken)
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct header token: want 200, got %d", rec.Code)
	}
}

func TestWrongTokenRejected(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	for _, tc := range []struct {
		name string
		set  func(r *http.Request)
	}{
		{"query", func(r *http.Request) { q := r.URL.Query(); q.Set("token", "nope"); r.URL.RawQuery = q.Encode() }},
		{"header", func(r *http.Request) { r.Header.Set(tokenHeader, "nope") }},
		{"cookie", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "nope"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			req.Header.Set("Accept", "text/html")
			tc.set(req)
			rec := httptest.NewRecorder()
			authedGate(t, sv).ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("wrong %s token: want 401, got %d", tc.name, rec.Code)
			}
		})
	}
}

// doLogin posts a token to sv.login and returns the recorder.
func doLogin(t *testing.T, sv *Server, token string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"token": {token}}.Encode()
	req := httptest.NewRequest("POST", "/login", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	sv.login(rec, req)
	return rec
}

func TestLoginSuccessSetsHttpOnlyCookie(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	rec := doLogin(t, sv, testToken)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("want redirect to /, got %q", loc)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("login must set a session cookie")
	}
	var sess *http.Cookie
	for _, c := range cookies {
		if c.Name == sessionCookie {
			sess = c
		}
	}
	if sess == nil {
		t.Fatalf("no %q cookie among %v", sessionCookie, cookies)
	}
	if !sess.HttpOnly {
		t.Fatal("session cookie must be HttpOnly so page JS can never read the token")
	}
	if sess.Value != testToken {
		t.Fatalf("cookie value should be the token, got %q", sess.Value)
	}

	// The issued cookie must authorize the gate.
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(sess)
	grec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(grec, req)
	if grec.Code != http.StatusOK {
		t.Fatalf("session cookie: want 200, got %d", grec.Code)
	}
}

func TestLoginFailureShowsHint(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	rec := doLogin(t, sv, "wrong")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Wrong token") {
		t.Fatalf("failed login should hint, got: %.120s", rec.Body.String())
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("failed login must not set a cookie")
	}
}

func TestLogoutClearsCookie(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	req := httptest.NewRequest("GET", "/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testToken})
	rec := httptest.NewRecorder()
	sv.logout(rec, req)
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("logout must expire the session cookie")
	}
}

func TestShowLoginRedirectsWhenAuthed(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	req := httptest.NewRequest("GET", "/login", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testToken})
	rec := httptest.NewRecorder()
	sv.showLogin(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("authed GET /login: want 303 to /, got %d", rec.Code)
	}
}

func TestShowLoginRendersFormWhenAnonymous(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	req := httptest.NewRequest("GET", "/login", nil)
	rec := httptest.NewRecorder()
	sv.showLogin(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("anonymous GET /login: want 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `action="/login"`) {
		t.Fatalf("want login form, got: %.120s", rec.Body.String())
	}
}

// doLoginAs posts a token to sv.login as the given XFF client IP.
func doLoginAs(t *testing.T, sv *Server, ip, token string) *httptest.ResponseRecorder {
	t.Helper()
	form := url.Values{"token": {token}}.Encode()
	req := httptest.NewRequest("POST", "/login", strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", ip)
	rec := httptest.NewRecorder()
	sv.login(rec, req)
	return rec
}

func TestLoginRateLimitBansAfterFourFailures(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	ip := "10.9.9.1"
	for i := 0; i < 3; i++ {
		if rec := doLoginAs(t, sv, ip, "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: want 401, got %d", i+1, rec.Code)
		}
	}
	// 4th failure inside 60s trips the ban: 429, not the login form.
	rec := doLoginAs(t, sv, ip, "wrong")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("4th failure: want 429, got %d", rec.Code)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatal("429 should carry a Retry-After hint")
	}
	// Banned IP stays banned — even the correct token is rejected.
	if rec := doLoginAs(t, sv, ip, testToken); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("banned + correct token: want 429, got %d", rec.Code)
	}
}

func TestLoginFailuresArePerIP(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	for i := 0; i < 3; i++ {
		doLoginAs(t, sv, "10.9.9.2", "wrong")
	}
	// A different IP is unaffected and can still log in.
	rec := doLoginAs(t, sv, "10.9.9.3", testToken)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("other IP login: want 303, got %d", rec.Code)
	}
}

func TestLoginSuccessResetsFailures(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	ip := "10.9.9.4"
	for i := 0; i < 3; i++ {
		doLoginAs(t, sv, ip, "wrong")
	}
	if rec := doLoginAs(t, sv, ip, testToken); rec.Code != http.StatusSeeOther {
		t.Fatalf("success: want 303, got %d", rec.Code)
	}
	// Counter reset: three more failures are 401s again, not a ban.
	for i := 0; i < 3; i++ {
		if rec := doLoginAs(t, sv, ip, "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("post-success failure %d: want 401, got %d", i+1, rec.Code)
		}
	}
}

func TestBannedIPBlockedAtGateEvenWithToken(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	ip := "10.9.9.5"
	for i := 0; i < 4; i++ {
		doLoginAs(t, sv, ip, "wrong")
	}
	req := httptest.NewRequest("GET", "/?token="+url.QueryEscape(testToken), nil)
	req.Header.Set("X-Forwarded-For", ip)
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("banned IP with correct token at gate: want 429, got %d", rec.Code)
	}
}

func TestExpiredBanPasses(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	ip := "10.9.9.6"
	sv.authMu.Lock()
	sv.bans[ip] = time.Now().Add(-time.Second)
	sv.authMu.Unlock()
	if sv.loginBanned(ip) {
		t.Fatal("expired ban should not block")
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Forwarded-For", ip)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	// Still unauthenticated, so the login page — not a 429.
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("want 401 login page, got %d", rec.Code)
	}
}

func TestClientIPPrefersXFF(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Forwarded-For", " 1.2.3.4, 5.6.7.8")
	if got := clientIP(req); got != "1.2.3.4" {
		t.Fatalf("want leftmost XFF entry, got %q", got)
	}
}

func TestClientIPFallsBackToRemoteAddr(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "9.8.7.6:1234"
	if got := clientIP(req); got != "9.8.7.6" {
		t.Fatalf("want RemoteAddr host, got %q", got)
	}
}

func sessionCookieFromRec(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	return nil
}

func TestSessionTTLIsThreeMonths(t *testing.T) {
	if sessionTTL != 90*24*time.Hour {
		t.Fatalf("sessionTTL should be ~3 months (90d), got %v", sessionTTL)
	}
}

func TestLoginSetsThreeMonthCookie(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	rec := doLoginAs(t, sv, "10.9.9.10", testToken)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("want 303, got %d", rec.Code)
	}
	c := sessionCookieFromRec(t, rec)
	if c == nil {
		t.Fatal("login must set a session cookie")
	}
	if c.MaxAge != int(sessionTTL.Seconds()) {
		t.Fatalf("cookie MaxAge should be a full TTL (%d), got %d", int(sessionTTL.Seconds()), c.MaxAge)
	}
}

func TestCookieSessionRenewsOnRequest(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	req := httptest.NewRequest("GET", "/partials/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testToken})
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	c := sessionCookieFromRec(t, rec)
	if c == nil {
		t.Fatal("cookie-authed request must re-issue the session cookie (sliding renewal)")
	}
	if c.MaxAge != int(sessionTTL.Seconds()) {
		t.Fatalf("renewed cookie MaxAge should be a full TTL (%d), got %d", int(sessionTTL.Seconds()), c.MaxAge)
	}
}

func TestQueryAuthDoesNotMintCookie(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	req := httptest.NewRequest("GET", "/?token="+url.QueryEscape(testToken), nil)
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	if c := sessionCookieFromRec(t, rec); c != nil {
		t.Fatal("query-authed request must not mint a session cookie")
	}
}

func TestStaleCookieNotRenewed(t *testing.T) {
	sv := newAuthTestServer(t, testToken)
	// Valid query token but a stale (rotated-out) cookie: request passes,
	// but the stale cookie must be left alone, not upgraded.
	req := httptest.NewRequest("GET", "/?token="+url.QueryEscape(testToken), nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "old-token"})
	rec := httptest.NewRecorder()
	authedGate(t, sv).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	if c := sessionCookieFromRec(t, rec); c != nil {
		t.Fatal("stale cookie must not be renewed/upgraded by query auth")
	}
}

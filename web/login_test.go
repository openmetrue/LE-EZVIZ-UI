package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func resetLoginState(t *testing.T) {
	t.Helper()
	oldCfg, oldBase, oldPath := cfg, *basePath, *configPath
	*basePath = ""
	*configPath = filepath.Join(t.TempDir(), "config.json")
	loginMu.Lock()
	loginFails = map[string][]time.Time{}
	loginMu.Unlock()
	t.Cleanup(func() {
		cfgMu.Lock()
		cfg = oldCfg
		cfgMu.Unlock()
		*basePath, *configPath = oldBase, oldPath
		loginMu.Lock()
		loginFails = map[string][]time.Time{}
		loginMu.Unlock()
	})
}

func bindTestAccount(t *testing.T) {
	t.Helper()
	cfgMu.Lock()
	cfg = Config{Email: "cam@example.test", Password: "secret", Region: "Russia", SessionSecret: "s3cr3t"}
	cfgMu.Unlock()
}

func postForm(path string, form url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "203.0.113.9:4321"
	return req
}

func TestValidSessionDeniedWithoutSecret(t *testing.T) {
	resetLoginState(t)
	bindTestAccount(t)
	cfgMu.Lock()
	cfg.SessionSecret = ""
	cfgMu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sessionValue(time.Now().Add(time.Hour))})
	if validSession(req) {
		t.Fatal("session must not validate before an account is bound")
	}
}

func TestLoginAuthenticatesWithEzvizAccount(t *testing.T) {
	resetLoginState(t)
	bindTestAccount(t)

	rec := httptest.NewRecorder()
	handleLogin(rec, postForm("/login", url.Values{"email": {" CAM@Example.test "}, "password": {"secret"}}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status=%d, want redirect on good credentials", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Location"), "/") {
		t.Fatalf("location=%q", rec.Header().Get("Location"))
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("good credentials must set the session cookie")
	}

	rec = httptest.NewRecorder()
	handleLogin(rec, postForm("/login", url.Values{"email": {"cam@example.test"}, "password": {"wrong"}}))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Incorrect email or password") {
		t.Fatalf("wrong password: status=%d, want the generic EZVIZ error", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			t.Fatal("wrong credentials must not set a session")
		}
	}
}

func TestLoginRateLimit(t *testing.T) {
	resetLoginState(t)
	bindTestAccount(t)
	bad := url.Values{"email": {"cam@example.test"}, "password": {"nope"}}
	for i := 0; i < 5; i++ {
		rec := httptest.NewRecorder()
		handleLogin(rec, postForm("/login", bad))
		if strings.Contains(rec.Body.String(), "Too many attempts") {
			t.Fatalf("rate limited too early (attempt %d)", i+1)
		}
	}
	rec := httptest.NewRecorder()
	handleLogin(rec, postForm("/login", url.Values{"email": {"cam@example.test"}, "password": {"secret"}}))
	if !strings.Contains(rec.Body.String(), "Too many attempts") {
		t.Fatal("sixth attempt within the window must be rate limited")
	}
}

func TestLoginPageIsBrandless(t *testing.T) {
	resetLoginState(t)
	bindTestAccount(t)
	rec := httptest.NewRecorder()
	handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	if strings.Contains(strings.ToLower(body), "ezviz") {
		t.Fatal("login page must not carry any vendor name, logo, or links")
	}
	if !strings.Contains(body, `<title>Sign in</title>`) || !strings.Contains(body, `name="email"`) {
		t.Fatal("login must be a plain sign-in card with an email field")
	}
	for _, forbidden := range []string{"Sign up", "Create Account", "Don't have an account"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("login page must not contain registration wording: %q", forbidden)
		}
	}
	if !strings.Contains(body, `noindex`) {
		t.Fatal("login page must ask crawlers to stay away")
	}
	if !strings.Contains(body, `#0e1015`) {
		t.Fatal("login page must use the dark theme")
	}
	if !strings.Contains(body, `action="/lang"`) || !strings.Contains(body, "Русский") {
		t.Fatal("login page must carry the language picker")
	}
}

func TestLoginPageShownWhileUnbound(t *testing.T) {
	resetLoginState(t)
	cfgMu.Lock()
	cfg = Config{Region: "Russia"}
	cfgMu.Unlock()
	rec := httptest.NewRecorder()
	handleLogin(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `name="password"`) {
		t.Fatalf("unbound account must still show the sign-in card, status=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handleInit(rec, httptest.NewRequest(http.MethodGet, "/init", nil))
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "/login") {
		t.Fatalf("/init must now redirect to /login, status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestFirstSignInBindsAccount(t *testing.T) {
	resetLoginState(t)
	cfgMu.Lock()
	cfg = Config{Region: "Russia"}
	cfgMu.Unlock()

	rec := httptest.NewRecorder()
	handleLogin(rec, postForm("/login", url.Values{"email": {"Cam@Example.test"}, "password": {"short"}}))
	if !strings.Contains(rec.Body.String(), "at least 8 characters") {
		t.Fatal("too-short password on first run must be rejected")
	}

	rec = httptest.NewRecorder()
	handleLogin(rec, postForm("/login", url.Values{"email": {"Cam@Example.test"}, "password": {"longenough"}}))
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "/setup") {
		t.Fatalf("first sign-in must bind and open setup, status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	c := cfgCopy()
	if c.Email != "cam@example.test" || c.Password != "longenough" || c.SessionSecret == "" {
		t.Fatalf("first sign-in did not bind the account: %+v", c)
	}

	// Bound now: wrong credentials get the generic error, correct ones pass.
	rec = httptest.NewRecorder()
	handleLogin(rec, postForm("/login", url.Values{"email": {"cam@example.test"}, "password": {"nope"}}))
	if !strings.Contains(rec.Body.String(), "Incorrect email or password") {
		t.Fatal("bound account must show the generic error")
	}
	rec = httptest.NewRecorder()
	handleLogin(rec, postForm("/login", url.Values{"email": {"cam@example.test"}, "password": {"longenough"}}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login after binding status=%d, want redirect", rec.Code)
	}
}

func TestCredChangeRotatesSessions(t *testing.T) {
	resetLoginState(t)
	bindTestAccount(t)
	orig := streamer
	streamer = NewStreamer()
	t.Cleanup(func() { streamer = orig })
	oldSecret := cfgCopy().SessionSecret

	rec := httptest.NewRecorder()
	req := postForm("/setup", url.Values{"form": {"ezviz"}, "email": {"cam@example.test"}, "password": {"newsecret"}, "region": {"Russia"}})
	handleSetup(rec, req)
	if cfgCopy().SessionSecret == oldSecret {
		t.Fatal("changing the EZVIZ password must rotate the session secret")
	}
	fresh := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			fresh = true
		}
	}
	if !fresh {
		t.Fatal("the acting browser should receive a cookie signed with the new secret")
	}
	if cfgCopy().Password != "newsecret" {
		t.Fatal("credentials should be saved")
	}
}


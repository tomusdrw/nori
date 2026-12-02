package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func newTestAuth(t *testing.T) *Auth {
	t.Helper()
	hash, err := HashPassword("secret")
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(hash, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func cookieByName(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestHashAndLogin(t *testing.T) {
	a := newTestAuth(t)
	if err := bcrypt.CompareHashAndPassword(a.passwordHash, []byte("secret")); err != nil {
		t.Fatal("password should match")
	}
	if err := bcrypt.CompareHashAndPassword(a.passwordHash, []byte("wrong")); err == nil {
		t.Fatal("wrong password should fail")
	}
}

func TestLoginCookieTTL(t *testing.T) {
	a := newTestAuth(t)

	tests := []struct {
		name     string
		remember bool
		wantTTL  time.Duration
	}{
		{"default session", false, sessionTTL},
		{"remember me", true, rememberTTL},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/login", nil)
			start := time.Now()
			if err := a.Login(rec, req, "secret", tc.remember); err != nil {
				t.Fatalf("login: %v", err)
			}

			cookies := rec.Result().Cookies()
			session := cookieByName(cookies, sessionCookie)
			csrf := cookieByName(cookies, csrfCookie)
			if session == nil || csrf == nil {
				t.Fatalf("missing cookies: session=%v csrf=%v", session, csrf)
			}
			// The session and CSRF cookies must expire together, otherwise a
			// remembered session would keep reading but fail every POST.
			if !session.Expires.Equal(csrf.Expires) {
				t.Errorf("session and csrf expiry differ: %v vs %v", session.Expires, csrf.Expires)
			}
			got := session.Expires.Sub(start)
			if got < tc.wantTTL-time.Minute || got > tc.wantTTL+time.Minute {
				t.Errorf("cookie TTL = %v, want ~%v", got, tc.wantTTL)
			}
		})
	}
}

// TestSlidingRefresh checks that a session past the halfway point of its idle
// window is re-issued with a fresh full-length expiry, preserving its TTL.
func TestSlidingRefresh(t *testing.T) {
	a := newTestAuth(t)
	ttl := time.Hour
	// Only a quarter of the window remains, i.e. past the half-life threshold.
	token, err := a.signSession("admin", ttl, time.Now().Add(ttl/4))
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})

	served := false
	a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = true
	})).ServeHTTP(rec, req)

	if !served {
		t.Fatal("authenticated handler was not reached")
	}
	refreshed := cookieByName(rec.Result().Cookies(), sessionCookie)
	if refreshed == nil {
		t.Fatal("expected a refreshed session cookie")
	}
	sess, err := a.verifySession(refreshed.Value)
	if err != nil {
		t.Fatalf("refreshed token invalid: %v", err)
	}
	if sess.ttl != ttl {
		t.Errorf("refreshed ttl = %v, want %v", sess.ttl, ttl)
	}
	if remaining := time.Until(sess.exp); remaining < ttl-time.Minute {
		t.Errorf("refreshed session has %v remaining, want ~%v", remaining, ttl)
	}
}

// TestSlidingNoRefreshWhenFresh checks that a session still in the first half
// of its window is not re-issued, so most requests set no cookie.
func TestSlidingNoRefreshWhenFresh(t *testing.T) {
	a := newTestAuth(t)
	ttl := time.Hour
	token, err := a.signSession("admin", ttl, time.Now().Add(ttl))
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})

	a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec, req)

	if c := cookieByName(rec.Result().Cookies(), sessionCookie); c != nil {
		t.Errorf("fresh session should not be refreshed, got Set-Cookie %q", c.Value)
	}
}

// TestExpiredSessionRejected guards the core expiry check the sliding logic
// relies on.
func TestExpiredSessionRejected(t *testing.T) {
	a := newTestAuth(t)
	token, err := a.signSession("admin", time.Hour, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.verifySession(token); err == nil {
		t.Fatal("expired session should be rejected")
	}
}

func TestPublishAuthIsolationAndSSO(t *testing.T) {
	a := newTestAuth(t)

	// 1. Valid nori_session cookie grants access on published ports (same-scheme SSO).
	adminRec := httptest.NewRecorder()
	if err := a.Login(adminRec, httptest.NewRequest(http.MethodPost, "/login", nil), "secret", false); err != nil {
		t.Fatal(err)
	}
	adminCookie := cookieByName(adminRec.Result().Cookies(), SessionCookie)
	if adminCookie == nil {
		t.Fatal("missing SessionCookie")
	}
	reqAdmin := httptest.NewRequest(http.MethodGet, "/", nil)
	reqAdmin.AddCookie(adminCookie)
	if !a.AuthenticatePublish(reqAdmin) {
		t.Fatal("AuthenticatePublish should accept valid nori_session")
	}

	// 2. Wrong password fails and sets no cookie.
	badRec := httptest.NewRecorder()
	if err := a.LoginPublish(badRec, httptest.NewRequest(http.MethodPost, "/__nori/auth/login", nil), "wrong", false); err == nil {
		t.Fatal("LoginPublish should reject wrong password")
	}
	if len(badRec.Result().Cookies()) != 0 {
		t.Fatalf("LoginPublish set cookies on failure: %v", badRec.Result().Cookies())
	}

	// 3. Valid LoginPublish on plain HTTP sets only nori_publish_session (non-Secure, HttpOnly, SameSite=Lax).
	pubRec := httptest.NewRecorder()
	if err := a.LoginPublish(pubRec, httptest.NewRequest(http.MethodPost, "http://nori.local:18001/__nori/auth/login", nil), "secret", false); err != nil {
		t.Fatalf("LoginPublish: %v", err)
	}
	pubCookies := pubRec.Result().Cookies()
	pubCookie := cookieByName(pubCookies, PublishSessionCookie)
	if pubCookie == nil {
		t.Fatalf("missing PublishSessionCookie in %v", pubCookies)
	}
	if cookieByName(pubCookies, SessionCookie) != nil || cookieByName(pubCookies, CSRFCookie) != nil {
		t.Fatalf("LoginPublish must not set admin cookies: %v", pubCookies)
	}
	if !pubCookie.HttpOnly || pubCookie.SameSite != http.SameSiteLaxMode || pubCookie.Secure {
		t.Fatalf("unexpected publish cookie flags: %+v", pubCookie)
	}

	// 4. Request with ONLY nori_publish_session passes AuthenticatePublish.
	reqPub := httptest.NewRequest(http.MethodGet, "/", nil)
	reqPub.AddCookie(pubCookie)
	if !a.AuthenticatePublish(reqPub) {
		t.Fatal("AuthenticatePublish should accept valid nori_publish_session")
	}

	// 5. Review Focus #1: Request with ONLY nori_publish_session MUST be rejected by admin Middleware.
	mwRec := httptest.NewRecorder()
	reachedAdmin := false
	a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reachedAdmin = true
	})).ServeHTTP(mwRec, reqPub)
	if reachedAdmin || mwRec.Code != http.StatusSeeOther {
		t.Fatalf("publish-only cookie reached admin middleware: reached=%v status=%d", reachedAdmin, mwRec.Code)
	}
	// Also verify swapping the publish token value into nori_session is rejected (distinct HMAC domain).
	spoofReq := httptest.NewRequest(http.MethodGet, "/", nil)
	spoofReq.AddCookie(&http.Cookie{Name: SessionCookie, Value: pubCookie.Value})
	spoofRec := httptest.NewRecorder()
	a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reachedAdmin = true
	})).ServeHTTP(spoofRec, spoofReq)
	if reachedAdmin || spoofRec.Code != http.StatusSeeOther {
		t.Fatalf("spoofed publish token accepted as nori_session: reached=%v status=%d", reachedAdmin, spoofRec.Code)
	}

	// 6. Logout clears all three cookies.
	logoutRec := httptest.NewRecorder()
	a.Logout(logoutRec)
	cleared := logoutRec.Result().Cookies()
	for _, name := range []string{SessionCookie, CSRFCookie, PublishSessionCookie} {
		c := cookieByName(cleared, name)
		if c == nil || c.MaxAge >= 0 {
			t.Fatalf("Logout did not clear %s: %+v", name, c)
		}
	}
}

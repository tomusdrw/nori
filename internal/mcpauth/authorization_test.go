package mcpauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"nori/internal/auth"
	"nori/internal/store"
)

// TestAuthorizeDefaultsOmittedResource reproduces an authorization URL
// generated without a resource parameter (as in the reported
// invalid_request): every other parameter is valid, including a loopback
// redirect on a non-standard port. The server has exactly one resource,
// so an omitted resource defaults to it; a present-but-wrong one is
// still rejected.
func TestAuthorizeDefaultsOmittedResource(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetMCPConfig(ctx, true, "https://nori.example", false); err != nil {
		t.Fatal(err)
	}
	hash, _ := auth.HashPassword("password")
	a, _ := auth.New(hash, make([]byte, 32))
	s := New(st, a)
	call := func(method, path, body string, cookies []*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://nori.example"+path, strings.NewReader(body))
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", "https://nori.example")
		}
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	registration := call(http.MethodPost, "/oauth/register", `{"client_name":"Agent","redirect_uris":["http://127.0.0.1:8791/callback"],"token_endpoint_auth_method":"none"}`, nil)
	if registration.Code != http.StatusCreated {
		t.Fatalf("registration: %d %s", registration.Code, registration.Body)
	}
	var client map[string]any
	if err := json.Unmarshal(registration.Body.Bytes(), &client); err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("a", 43)
	challenge := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"client_id":             {client["client_id"].(string)},
		"redirect_uri":          {"http://127.0.0.1:8791/callback"},
		"response_type":         {"code"},
		"code_challenge_method": {"S256"},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"scope":                 {"nori:read nori:write"},
		"state":                 {"test-state"},
	}
	lw := httptest.NewRecorder()
	lr := httptest.NewRequest(http.MethodPost, "https://nori.example/login", nil)
	if err := a.Login(lw, lr, "password", false); err != nil {
		t.Fatal(err)
	}
	cookies := lw.Result().Cookies()
	for _, cookie := range cookies {
		if cookie.Name == "nori_csrf" {
			params.Set("csrf_token", cookie.Value)
		}
	}
	if params.Get("csrf_token") == "" {
		t.Fatal("login did not issue a CSRF token")
	}
	if w := call(http.MethodGet, "/oauth/authorize?"+params.Encode(), "", cookies); w.Code != http.StatusOK {
		t.Fatalf("authorize without resource: %d %s", w.Code, w.Body)
	}
	wrong, err := url.ParseQuery(params.Encode())
	if err != nil {
		t.Fatal(err)
	}
	wrong.Set("resource", "https://other.example/mcp")
	if w := call(http.MethodGet, "/oauth/authorize?"+wrong.Encode(), "", cookies); w.Code != http.StatusBadRequest {
		t.Fatalf("authorize with wrong resource accepted: %d %s", w.Code, w.Body)
	}
	params.Set("decision", "allow")
	w := call(http.MethodPost, "/oauth/authorize", params.Encode(), cookies)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("authorize POST without resource: %d %s", w.Code, w.Body)
	}
	redirect, err := url.Parse(w.Header().Get("Location"))
	if err != nil || redirect.Query().Get("code") == "" || redirect.Query().Get("state") != "test-state" {
		t.Fatalf("authorization did not issue a code: %d %s", w.Code, w.Header().Get("Location"))
	}
	token := url.Values{
		"client_id":     {params.Get("client_id")},
		"grant_type":    {"authorization_code"},
		"code":          {redirect.Query().Get("code")},
		"redirect_uri":  {params.Get("redirect_uri")},
		"code_verifier": {verifier},
	}
	if w := call(http.MethodPost, "/oauth/token", token.Encode(), nil); w.Code != http.StatusOK {
		t.Fatalf("token exchange without resource: %d %s", w.Code, w.Body)
	}
}

package publish

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"nori/internal/auth"
	"nori/internal/config"
	"nori/internal/deploytemplate"
	"nori/internal/docker"
	"nori/internal/store"
)

func pickFreePortRange(t *testing.T, count int) int {
	t.Helper()
	for attempt := 0; attempt < 50; attempt++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		start := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		if start < 1024 || start+count-1 > 65535 {
			continue
		}
		var held []net.Listener
		ok := true
		for p := start; p < start+count; p++ {
			l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if err != nil {
				ok = false
				break
			}
			held = append(held, l)
		}
		for _, l := range held {
			l.Close()
		}
		if ok {
			return start
		}
	}
	t.Fatalf("could not find %d contiguous free ports", count)
	return 0
}

func TestPublishManagerProxyAuthAndLifecycle(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	st, err := store.Open(filepath.Join(t.TempDir(), "nori.db"), key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hash, err := auth.HashPassword("admin-secret")
	if err != nil {
		t.Fatal(err)
	}
	a, err := auth.New(hash, key)
	if err != nil {
		t.Fatal(err)
	}

	// Upstream server supporting normal HTTP, SSE streaming, WebSocket echo, and cookie/header inspection.
	wsUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	sseRelease := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			flusher := w.(http.Flusher)
			fmt.Fprint(w, "data: first\n\n")
			flusher.Flush()
			select {
			case <-sseRelease:
			case <-r.Context().Done():
			}
		case "/ws":
			conn, err := wsUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(mt, append([]byte("echo:"), msg...))
		default:
			w.Header().Set("X-Upstream-Host", r.Host)
			w.Header().Set("X-Upstream-Cookie", r.Header.Get("Cookie"))
			w.Header().Set("X-Upstream-XFH", r.Header.Get("X-Forwarded-Host"))
			w.Header().Set("X-Upstream-XFP", r.Header.Get("X-Forwarded-Proto"))
			w.Header().Set("X-Upstream-Path", r.URL.Path)
			_, _ = w.Write([]byte("ok:" + r.URL.Path))
		}
	}))
	defer upstream.Close()
	defer close(sseRelease)

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	upHost, upPortStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	upPort, err := strconv.Atoi(upPortStr)
	if err != nil {
		t.Fatal(err)
	}

	startPort := pickFreePortRange(t, 2)
	cfg := config.PublishConfig{
		RangeStart: startPort,
		RangeEnd:   startPort + 1,
		Bind:       "127.0.0.1",
		Network:    "nori-publish",
		Scheme:     "http",
	}
	st.SetPublishPool(cfg.RangeStart, cfg.RangeEnd)

	// Review Focus #5: multiple containers for same service; app container must be selected over postgres/candidate.
	dk := &docker.Fake{
		Containers: map[string][]docker.Container{
			"sadoc": {
				{Name: "sadoc-pg", State: "running", Labels: map[string]string{"nori.service": "sadoc", "nori.role": "postgres"}, NetworkIPs: map[string]string{"nori-publish": "10.255.255.2"}},
				{Name: "sadoc-cand", State: "running", Labels: map[string]string{"nori.service": "sadoc", "nori.role": "candidate"}, NetworkIPs: map[string]string{"nori-publish": "10.255.255.3"}},
				{Name: "sadoc-app", State: "running", Labels: map[string]string{"nori.service": "sadoc", "nori.role": "app"}, NetworkIPs: map[string]string{"nori-publish": upHost}},
			},
		},
	}

	svc := &store.Service{
		Name:                 "sadoc",
		WatchedImage:         "ghcr.io/tomusdrw/sadoc:main",
		Policy:               store.PolicyManual,
		DeployScript:         "echo hi",
		PublishEnabled:       true,
		PublishContainerPort: upPort,
		PublishRequireAuth:   true,
	}
	if err := st.SaveServiceConfig(ctx, svc, nil, nil); err != nil {
		t.Fatal(err)
	}
	assignedPort := *svc.PublishPort

	mgr := NewManager(cfg, st, dk, a, "nori")
	if err := mgr.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	if got := mgr.ServiceStatus(svc); got != "active" {
		t.Fatalf("ServiceStatus = %q, want active", got)
	}

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", assignedPort)
	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}

	// 5a. Unauthenticated browser GET -> 200 login HTML form posting to /__nori/auth/login.
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/dashboard?x=1", nil)
	req.Header.Set("Accept", "text/html")
	resp, err := noRedirectClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(bodyBytes), "/__nori/auth/login") {
		t.Fatalf("unauthenticated HTML response: status=%d body=%s", resp.StatusCode, string(bodyBytes))
	}

	// 5b. Unauthenticated API GET -> 401 Unauthorized.
	apiReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/status", nil)
	apiReq.Header.Set("Accept", "application/json")
	apiResp, err := noRedirectClient.Do(apiReq)
	if err != nil {
		t.Fatal(err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API status = %d, want 401", apiResp.StatusCode)
	}

	// 5c. Review Focus #1 & #3: Unauthenticated POST /__nori/auth/login with open redirect -> sets nori_publish_session only, redirects to /.
	form := url.Values{"password": {"admin-secret"}, "next": {"//evil.example/steal"}}
	loginReq, _ := http.NewRequest(http.MethodPost, baseURL+"/__nori/auth/login", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginReq.Header.Set("Origin", baseURL)
	loginResp, err := noRedirectClient.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusSeeOther || loginResp.Header.Get("Location") != "/" {
		t.Fatalf("login redirect: status=%d location=%q", loginResp.StatusCode, loginResp.Header.Get("Location"))
	}
	var pubCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == auth.SessionCookie {
			t.Fatal("publish login must not set nori_session")
		}
		if c.Name == auth.PublishSessionCookie {
			pubCookie = c
		}
	}
	if pubCookie == nil {
		t.Fatal("missing nori_publish_session cookie")
	}

	// 1 & 4 (Review Focus #2): Authenticated proxy request scrubs all Nori cookies while preserving app cookies + headers.
	authedReq, _ := http.NewRequest(http.MethodGet, baseURL+"/hello", nil)
	authedReq.Header.Set("Cookie", fmt.Sprintf("%s=a; app_sid=keep; %s=b; %s=%s; theme=dark",
		auth.SessionCookie, auth.CSRFCookie, auth.PublishSessionCookie, pubCookie.Value))
	authedResp, err := noRedirectClient.Do(authedReq)
	if err != nil {
		t.Fatal(err)
	}
	gotBody, _ := io.ReadAll(authedResp.Body)
	authedResp.Body.Close()
	if authedResp.StatusCode != http.StatusOK || string(gotBody) != "ok:/hello" {
		t.Fatalf("proxied response: status=%d body=%q", authedResp.StatusCode, string(gotBody))
	}
	if got := authedResp.Header.Get("X-Upstream-Cookie"); got != "app_sid=keep; theme=dark" {
		t.Fatalf("upstream Cookie = %q, want %q", got, "app_sid=keep; theme=dark")
	}
	if got := authedResp.Header.Get("X-Upstream-Host"); got != fmt.Sprintf("127.0.0.1:%d", assignedPort) {
		t.Fatalf("upstream Host = %q, want 127.0.0.1:%d", got, assignedPort)
	}
	if got := authedResp.Header.Get("X-Upstream-XFP"); got != "http" {
		t.Fatalf("upstream X-Forwarded-Proto = %q, want http", got)
	}

	// 5d (Review Focus #3): Authenticated /login and /__nori/auth/login pass straight to upstream (no hijack).
	for _, p := range []string{"/login", "/__nori/auth/login"} {
		r, _ := http.NewRequest(http.MethodGet, baseURL+p, nil)
		r.AddCookie(pubCookie)
		res, err := noRedirectClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || string(b) != "ok:"+p {
			t.Fatalf("authenticated %s hijacked: status=%d body=%q", p, res.StatusCode, string(b))
		}
	}

	// 5e. Same-scheme SSO with nori_session works without re-login.
	adminRec := httptest.NewRecorder()
	if err := a.Login(adminRec, httptest.NewRequest(http.MethodPost, "/login", nil), "admin-secret", false); err != nil {
		t.Fatal(err)
	}
	ssoReq, _ := http.NewRequest(http.MethodGet, baseURL+"/sso", nil)
	for _, c := range adminRec.Result().Cookies() {
		ssoReq.AddCookie(c)
	}
	ssoResp, err := noRedirectClient.Do(ssoReq)
	if err != nil {
		t.Fatal(err)
	}
	ssoResp.Body.Close()
	if ssoResp.StatusCode != http.StatusOK {
		t.Fatalf("SSO via nori_session status = %d, want 200", ssoResp.StatusCode)
	}

	// 2. SSE streaming flushes first event before upstream closes.
	sseReq, _ := http.NewRequest(http.MethodGet, baseURL+"/sse", nil)
	sseReq.AddCookie(pubCookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(sseResp.Body)
	line, err := reader.ReadString('\n')
	sseResp.Body.Close()
	if err != nil || strings.TrimSpace(line) != "data: first" {
		t.Fatalf("SSE first line = %q, err=%v", line, err)
	}

	// 3. WebSocket upgrade works through the published port.
	wsHeaders := http.Header{}
	wsHeaders.Add("Cookie", pubCookie.Name+"="+pubCookie.Value)
	wsConn, _, err := websocket.DefaultDialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/ws", assignedPort), wsHeaders)
	if err != nil {
		t.Fatalf("WebSocket dial: %v", err)
	}
	if err := wsConn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_, wsReply, err := wsConn.ReadMessage()
	wsConn.Close()
	if string(wsReply) != "echo:ping" {
		t.Fatalf("WebSocket reply = %q, want echo:ping", string(wsReply))
	}

	// 8a. Live update: switch RequireAuth=false without dropping listener; cookie scrubbing STILL active.
	prev, _ := st.GetService(ctx, svc.ID)
	upd := *prev
	upd.PublishRequireAuth = false
	if err := st.SaveServiceConfig(ctx, &upd, nil, prev); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	openReq, _ := http.NewRequest(http.MethodGet, baseURL+"/public", nil)
	openReq.Header.Set("Cookie", fmt.Sprintf("%s=leak; app=ok", auth.SessionCookie))
	openResp, err := noRedirectClient.Do(openReq)
	if err != nil {
		t.Fatal(err)
	}
	openResp.Body.Close()
	if openResp.StatusCode != http.StatusOK || openResp.Header.Get("X-Upstream-Cookie") != "app=ok" {
		t.Fatalf("public mode response: status=%d cookie=%q", openResp.StatusCode, openResp.Header.Get("X-Upstream-Cookie"))
	}

	// 9. Container stopped -> clean 503 error page mentioning service name.
	dk.Containers["sadoc"] = nil
	mgr.InvalidateTarget("sadoc")
	downResp, err := noRedirectClient.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	downBody, _ := io.ReadAll(downResp.Body)
	downResp.Body.Close()
	if downResp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(downBody), "sadoc") {
		t.Fatalf("stopped container response: status=%d body=%s", downResp.StatusCode, string(downBody))
	}

	// 7. Review Focus #4: Service with out-of-range PublishPort is not bound and reported as out_of_range.
	outPort := startPort + 10
	outSvc := &store.Service{
		Name:                 "out-of-range",
		WatchedImage:         "nginx:latest",
		Policy:               store.PolicyManual,
		DeployScript:         "echo hi",
		PublishEnabled:       true,
		PublishContainerPort: 80,
		PublishRequireAuth:   true,
	}
	st.SetPublishPool(outPort, outPort)
	if err := st.SaveServiceConfig(ctx, outSvc, nil, nil); err != nil {
		t.Fatal(err)
	}
	st.SetPublishPool(cfg.RangeStart, cfg.RangeEnd)
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile with out-of-range service failed: %v", err)
	}
	if got := mgr.ServiceStatus(outSvc); got != "out_of_range" {
		t.Fatalf("out-of-range ServiceStatus = %q, want out_of_range", got)
	}
	snap, err := mgr.PoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Enabled || snap.TotalPorts != 2 || snap.AvailablePorts != 1 {
		t.Fatalf("unexpected PoolSnapshot: %+v", snap)
	}

	// 8b. Disabling publish stops listener cleanly.
	prev2, _ := st.GetService(ctx, svc.ID)
	dis := *prev2
	dis.PublishEnabled = false
	if err := st.SaveServiceConfig(ctx, &dis, nil, prev2); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := noRedirectClient.Get(baseURL + "/"); err == nil {
		t.Fatal("expected connection error after disabling publish")
	}
}

func TestSelectTargetIPTemplatePromotedAndDB(t *testing.T) {
	plan, err := deploytemplate.BuildPlan(deploytemplate.Input{
		ServiceID:   7,
		ServiceName: "webapp",
		TargetImage: "ghcr.io/acme/webapp@sha256:abc",
		Config: deploytemplate.Config{
			Mode:          deploytemplate.ModePostgres,
			Version:       1,
			InternalPort:  3000,
			RestartPolicy: deploytemplate.RestartUnlessStopped,
			Health:        deploytemplate.HealthCheck{Command: "true", TimeoutSeconds: 30},
			Postgres: &deploytemplate.PostgresConfig{
				Image: "postgres:16.4", Database: "app", User: "app",
				PasswordEnv: "POSTGRES_PASSWORD", ConnectionURLEnv: "DATABASE_URL", ReadyTimeoutSeconds: 30,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Real Docker/Podman rename keeps AppCandidate.Labels (nori.role=candidate) on promoted AppCurrent and AppRollback.
	// Database container carries nori.role=db.
	containers := []docker.Container{
		{Name: plan.Database.Name, State: "running", Labels: plan.Database.Labels, NetworkIPs: map[string]string{"nori-publish": "10.0.0.2"}},
		{Name: plan.AppRollback.Name, State: "running", Labels: plan.AppCandidate.Labels, NetworkIPs: map[string]string{"nori-publish": "10.0.0.3"}},
		{Name: plan.AppCandidate.Name, State: "running", Labels: plan.AppCandidate.Labels, NetworkIPs: map[string]string{"nori-publish": "10.0.0.4"}},
		{Name: plan.AppCurrent.Name, State: "running", Labels: plan.AppCandidate.Labels, NetworkIPs: map[string]string{"nori-publish": "10.0.0.5"}},
	}
	ip, err := selectTargetIP(containers, "nori-publish", nil)
	if err != nil || ip != "10.0.0.5" {
		t.Fatalf("selectTargetIP(promoted template) = %q, %v; want 10.0.0.5, nil", ip, err)
	}

	// If only the DB container is running, must NOT route to it.
	if ip, err := selectTargetIP(containers[:1], "nori-publish", nil); err == nil {
		t.Fatalf("selectTargetIP(db only) = %q, nil; want error", ip)
	}
}

func TestPublishProxyHardening(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	st, err := store.Open(filepath.Join(t.TempDir(), "hardening.db"), key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hash, _ := auth.HashPassword("pw")
	a, _ := auth.New(hash, key)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Got-Cookie", strings.Join(r.Header.Values("Cookie"), "; "))
		// Upstream attempts cookie tossing of Nori cookies alongside its own cookie.
		w.Header().Add("Set-Cookie", auth.SessionCookie+"=tossed; Path=/")
		w.Header().Add("Set-Cookie", auth.CSRFCookie+"=tossed; Path=/")
		w.Header().Add("Set-Cookie", auth.PublishSessionCookie+"=tossed; Path=/")
		w.Header().Add("Set-Cookie", "app_sess=keep; Path=/")
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	u, _ := url.Parse(upstream.URL)
	upHost, upPortStr, _ := net.SplitHostPort(u.Host)
	upPort, _ := strconv.Atoi(upPortStr)

	startPort := pickFreePortRange(t, 1)
	cfg := config.PublishConfig{
		RangeStart: startPort,
		RangeEnd:   startPort,
		Bind:       "127.0.0.1",
		Network:    "nori-publish",
		Scheme:     "https",
	}
	st.SetPublishPool(startPort, startPort)
	dk := &docker.Fake{
		Containers: map[string][]docker.Container{
			"app": {{Name: "app", State: "running", NetworkIPs: map[string]string{"nori-publish": upHost}}},
		},
	}
	svc := &store.Service{
		Name: "app", WatchedImage: "nginx:latest", Policy: store.PolicyManual, DeployScript: "echo hi",
		PublishEnabled: true, PublishContainerPort: upPort, PublishRequireAuth: true,
	}
	if err := st.SaveServiceConfig(ctx, svc, nil, nil); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(cfg, st, dk, a, "nori")
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", startPort)
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}

	// 1. Scheme=https mints nori_publish_session with Secure=true even behind TLS terminator.
	form := url.Values{"password": {"pw"}, "next": {"/"}}
	loginReq, _ := http.NewRequest(http.MethodPost, baseURL+"/__nori/auth/login", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginResp, err := client.Do(loginReq)
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	var pubCookie *http.Cookie
	for _, c := range loginResp.Cookies() {
		if c.Name == auth.PublishSessionCookie {
			pubCookie = c
		}
	}
	if pubCookie == nil || !pubCookie.Secure {
		t.Fatalf("expected Secure nori_publish_session when Scheme=https, got %+v", pubCookie)
	}

	// 2. Multi-header Cookie scrubbing strips Nori cookies across all Cookie headers.
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/", nil)
	req.Header.Add("Cookie", auth.PublishSessionCookie+"="+pubCookie.Value)
	req.Header.Add("Cookie", "app_sid=keep")
	req.Header.Add("Cookie", auth.SessionCookie+"=leak; theme=dark")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("X-Got-Cookie"); got != "app_sid=keep; theme=dark" {
		t.Fatalf("multi-header scrubbed Cookie = %q, want %q", got, "app_sid=keep; theme=dark")
	}

	// 3. Upstream Set-Cookie tossing of Nori cookies is stripped while app_sess is preserved.
	var gotNames []string
	for _, c := range resp.Cookies() {
		gotNames = append(gotNames, c.Name)
	}
	if len(gotNames) != 1 || gotNames[0] != "app_sess" {
		t.Fatalf("response Set-Cookie names = %v, want [app_sess]", gotNames)
	}

	// 4. Cross-origin POST /__nori/auth/login is rejected with 403.
	crossReq, _ := http.NewRequest(http.MethodPost, baseURL+"/__nori/auth/login", strings.NewReader(form.Encode()))
	crossReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	crossReq.Header.Set("Origin", "https://evil.example")
	crossResp, err := client.Do(crossReq)
	if err != nil {
		t.Fatal(err)
	}
	crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin login status = %d, want 403", crossResp.StatusCode)
	}

	// 5. Wrong password returns 401 Unauthorized without setting publish cookie.
	badForm := url.Values{"password": {"wrong"}, "next": {"/"}}
	badReq, _ := http.NewRequest(http.MethodPost, baseURL+"/__nori/auth/login", strings.NewReader(badForm.Encode()))
	badReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badResp, err := client.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badBody, _ := io.ReadAll(badResp.Body)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d, want 401", badResp.StatusCode)
	}
	if !strings.Contains(string(badBody), "Invalid credentials.") {
		t.Fatalf("wrong password body missing error message: %s", string(badBody))
	}
	if len(badResp.Cookies()) != 0 {
		t.Fatalf("wrong password unexpectedly set cookies: %+v", badResp.Cookies())
	}

	// 6. Oversized login POST body is rejected with 400 Bad Request.
	hugeBody := "password=" + strings.Repeat("a", 8192)
	hugeReq, _ := http.NewRequest(http.MethodPost, baseURL+"/__nori/auth/login", strings.NewReader(hugeBody))
	hugeReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hugeResp, err := client.Do(hugeReq)
	if err != nil {
		t.Fatal(err)
	}
	hugeResp.Body.Close()
	if hugeResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized login body status = %d, want 400", hugeResp.StatusCode)
	}
}

type rotatingIPDocker struct {
	*docker.Fake
	ips   []string
	calls int
}

func (r *rotatingIPDocker) ListByService(_ context.Context, _ string) ([]docker.Container, error) {
	idx := r.calls
	if idx >= len(r.ips) {
		idx = len(r.ips) - 1
	}
	r.calls++
	return []docker.Container{
		{Name: "flaky", State: "running", NetworkIPs: map[string]string{"nori-publish": r.ips[idx]}},
	}, nil
}

func TestPublishProxyBoundedRetry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "retry.db"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pick an unused port on loopback to guarantee immediate connection refused.
	closedPort := pickFreePortRange(t, 1)
	startPort := pickFreePortRange(t, 1)
	cfg := config.PublishConfig{
		RangeStart: startPort,
		RangeEnd:   startPort,
		Bind:       "127.0.0.1",
		Network:    "nori-publish",
		Scheme:     "http",
	}
	st.SetPublishPool(startPort, startPort)

	dk := &rotatingIPDocker{
		Fake: &docker.Fake{},
		ips:  []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"},
	}
	svc := &store.Service{
		Name: "flaky", WatchedImage: "nginx:latest", Policy: store.PolicyManual, DeployScript: "echo hi",
		PublishEnabled: true, PublishContainerPort: closedPort, PublishRequireAuth: false,
	}
	if err := st.SaveServiceConfig(ctx, svc, nil, nil); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cfg, st, dk, nil, "nori")
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", startPort))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if dk.calls != 2 {
		t.Fatalf("ListByService calls = %d, want 2 (initial + 1 bounded retry)", dk.calls)
	}
}

package publish

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"nori/internal/auth"
	"nori/internal/docker"
)

const publishLoginPath = "/__nori/auth/login"

var (
	errNoRunningContainer = errors.New("no running container found")
	errNoSharedNetwork    = errors.New("container is not attached to the publish network")
)

func (m *Manager) servePort(pl *portListener, w http.ResponseWriter, r *http.Request) {
	route := pl.route.Load()
	if route == nil {
		renderErrorPage(w, http.StatusServiceUnavailable, "Service unavailable", "No route configured for this port.")
		return
	}
	if route.requireAuth && m.auth != nil && !m.auth.AuthenticatePublish(r) {
		m.handleUnauthenticated(route, w, r)
		return
	}

	targetIP, err := m.resolveTargetIP(r.Context(), route.serviceName, false)
	if err != nil {
		m.writeTargetError(w, route, err)
		return
	}
	m.proxyRequest(w, r, route, targetIP, true)
}

func (m *Manager) handleUnauthenticated(route *routeConfig, w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == publishLoginPath {
		if !sameHostOrigin(r) {
			http.Error(w, "invalid origin", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		next := safePublishNext(r.FormValue("next"))
		remember := r.FormValue("remember") != ""
		loginReq := r
		if m.cfg.Scheme == "https" {
			loginReq = r.WithContext(auth.WithSecureCookies(r.Context()))
		}
		if err := m.auth.LoginPublish(w, loginReq, r.FormValue("password"), remember); err != nil {
			renderLoginPage(w, http.StatusUnauthorized, route.serviceName, next, "Invalid credentials.")
			return
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	if acceptsHTML(r) {
		renderLoginPage(w, http.StatusOK, route.serviceName, safePublishNext(r.URL.RequestURI()), "")
		return
	}
	http.Error(w, "authentication required", http.StatusUnauthorized)
}

func sameHostOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func safePublishNext(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n") {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" {
		return "/"
	}
	return u.RequestURI()
}

func acceptsHTML(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

func (m *Manager) proxyRequest(w http.ResponseWriter, r *http.Request, route *routeConfig, targetIP string, allowRetry bool) {
	target := &url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(targetIP, fmt.Sprintf("%d", route.containerPort)),
	}
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			if pr.In.TLS != nil || m.cfg.Scheme == "https" {
				pr.Out.Header.Set("X-Forwarded-Proto", "https")
			} else {
				pr.Out.Header.Set("X-Forwarded-Proto", "http")
			}
			if cookieValues := pr.In.Header.Values("Cookie"); len(cookieValues) > 0 {
				scrubbed := scrubNoriCookies(strings.Join(cookieValues, "; "))
				if scrubbed == "" {
					pr.Out.Header.Del("Cookie")
				} else {
					pr.Out.Header.Set("Cookie", scrubbed)
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if setCookies := resp.Header.Values("Set-Cookie"); len(setCookies) > 0 {
				kept := make([]string, 0, len(setCookies))
				for _, sc := range setCookies {
					name, _, _ := strings.Cut(strings.TrimSpace(sc), "=")
					name = strings.TrimSpace(name)
					if isNoriCookieName(name) {
						continue
					}
					kept = append(kept, sc)
				}
				if len(kept) == 0 {
					resp.Header.Del("Set-Cookie")
				} else {
					resp.Header["Set-Cookie"] = kept
				}
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, proxyErr error) {
			m.InvalidateTarget(route.serviceName)
			if allowRetry && (req.Method == http.MethodGet || req.Method == http.MethodHead) {
				if freshIP, err := m.resolveTargetIP(req.Context(), route.serviceName, true); err == nil && freshIP != targetIP {
					m.proxyRequest(rw, req, route, freshIP, false)
					return
				}
			}
			renderErrorPage(rw, http.StatusBadGateway,
				fmt.Sprintf("Cannot reach %s", route.serviceName),
				fmt.Sprintf("Upstream %s:%d did not respond (%v). Ensure the service is listening on 0.0.0.0:%d.", targetIP, route.containerPort, proxyErr, route.containerPort))
		},
	}
	proxy.ServeHTTP(w, r)
}

func (m *Manager) writeTargetError(w http.ResponseWriter, route *routeConfig, err error) {
	switch {
	case errors.Is(err, errNoRunningContainer):
		renderErrorPage(w, http.StatusServiceUnavailable,
			fmt.Sprintf("%s is not running", route.serviceName),
			fmt.Sprintf("No running container was found for service %q.", route.serviceName))
	case errors.Is(err, errNoSharedNetwork):
		renderErrorPage(w, http.StatusBadGateway,
			fmt.Sprintf("%s is not connected to %s", route.serviceName, m.cfg.Network),
			fmt.Sprintf("Attach service %q to network %q (for custom scripts, pass --network \"$NORI_PUBLISH_NETWORK\").", route.serviceName, m.cfg.Network))
	default:
		renderErrorPage(w, http.StatusBadGateway,
			fmt.Sprintf("Cannot route to %s", route.serviceName),
			err.Error())
	}
}

func (m *Manager) resolveTargetIP(ctx context.Context, serviceName string, bypassCache bool) (string, error) {
	now := time.Now()
	if !bypassCache {
		m.cacheMu.Lock()
		entry, ok := m.targetCache[serviceName]
		m.cacheMu.Unlock()
		if ok && now.Before(entry.expires) {
			return entry.ip, nil
		}
	}

	containers, err := m.docker.ListByService(ctx, serviceName)
	if err != nil {
		return "", err
	}
	var selfNets []string
	if m.selfContainer != "" {
		selfNets, _ = m.docker.SelfNetworks(ctx, m.selfContainer)
	}
	ip, err := selectTargetIP(containers, m.cfg.Network, selfNets)
	if err != nil {
		return "", err
	}
	m.cacheMu.Lock()
	m.targetCache[serviceName] = cachedTarget{ip: ip, expires: now.Add(targetCacheTTL)}
	m.cacheMu.Unlock()
	return ip, nil
}

func selectTargetIP(containers []docker.Container, publishNetwork string, selfNetworks []string) (string, error) {
	var preferred []docker.Container
	var others []docker.Container
	for _, c := range containers {
		if c.State != "running" {
			continue
		}
		role := c.Labels["nori.role"]
		if role == "router" || role == "db" || role == "postgres" || strings.HasSuffix(c.Name, "-postgres") {
			continue
		}
		if strings.HasSuffix(c.Name, "-candidate") || strings.HasSuffix(c.Name, "-rollback") || role == "rollback" {
			continue
		}
		// Promoted template app containers are renamed from nori-<id>-app-candidate
		// to nori-<id>-app; Docker/Podman keep the immutable nori.role=candidate label.
		if role == "candidate" && !strings.HasSuffix(c.Name, "-app") {
			continue
		}
		if role == "app" || (role == "candidate" && strings.HasSuffix(c.Name, "-app")) {
			preferred = append(preferred, c)
		} else {
			others = append(others, c)
		}
	}
	candidates := append(preferred, others...)
	if len(candidates) == 0 {
		return "", errNoRunningContainer
	}
	// Prefer the configured publish network first.
	for _, c := range candidates {
		if ip := c.NetworkIPs[publishNetwork]; ip != "" {
			return ip, nil
		}
	}
	// Fallback: any bridge network shared with Nori's own container.
	for _, c := range candidates {
		for _, netName := range selfNetworks {
			if ip := c.NetworkIPs[netName]; ip != "" {
				return ip, nil
			}
		}
	}
	return "", errNoSharedNetwork
}

func isNoriCookieName(name string) bool {
	return name == auth.SessionCookie || name == auth.CSRFCookie || name == auth.PublishSessionCookie
}

// scrubNoriCookies removes Nori's own session and CSRF cookies from a Cookie
// header while preserving all other cookies intact.
func scrubNoriCookies(raw string) string {
	parts := strings.Split(raw, ";")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		name, _, _ := strings.Cut(trimmed, "=")
		name = strings.TrimSpace(name)
		if isNoriCookieName(name) {
			continue
		}
		kept = append(kept, trimmed)
	}
	return strings.Join(kept, "; ")
}

func renderLoginPage(w http.ResponseWriter, status int, serviceName, next, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	errBlock := ""
	if errMsg != "" {
		errBlock = fmt.Sprintf(`<p style="color:#f87171;margin:0 0 12px">%s</p>`, html.EscapeString(errMsg))
	}
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Sign in — %s</title></head><body style="font-family:system-ui,sans-serif;background:#111318;color:#e5e7eb;display:grid;place-items:center;min-height:100vh;margin:0"><form method="post" action="%s" style="background:#1a1d24;border:1px solid #2c313c;border-radius:10px;padding:24px;width:min(340px,90vw)"><h1 style="font-size:18px;margin:0 0 6px">Sign in to %s</h1><p style="color:#9ca3af;font-size:14px;margin:0 0 16px">Protected by Nori administrator login.</p>%s<input type="hidden" name="next" value="%s"><label style="display:block;font-size:13px;margin-bottom:6px">Admin password</label><input type="password" name="password" required autofocus autocomplete="current-password" style="width:100%%;box-sizing:border-box;padding:8px 10px;border-radius:6px;border:1px solid #374151;background:#0f1117;color:#fff;margin-bottom:12px"><label style="display:flex;align-items:center;gap:6px;font-size:13px;color:#9ca3af;margin-bottom:16px"><input type="checkbox" name="remember" value="1"> Remember for 30 days</label><button type="submit" style="width:100%%;padding:9px;border:0;border-radius:6px;background:#3b82f6;color:#fff;font-weight:600;cursor:pointer">Sign in</button></form></body></html>`,
		html.EscapeString(serviceName), publishLoginPath, html.EscapeString(serviceName), errBlock, html.EscapeString(next))
}

func renderErrorPage(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>%d %s</title></head><body style="font-family:system-ui,sans-serif;background:#111318;color:#e5e7eb;display:grid;place-items:center;min-height:100vh;margin:0"><div style="background:#1a1d24;border:1px solid #2c313c;border-radius:10px;padding:24px;max-width:480px"><h1 style="font-size:18px;margin:0 0 8px">%s</h1><p style="color:#9ca3af;margin:0;line-height:1.5">%s</p></div></body></html>`,
		status, html.EscapeString(title), html.EscapeString(title), html.EscapeString(detail))
}

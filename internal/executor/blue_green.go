package executor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"nori/internal/deploytemplate"
	"nori/internal/docker"
)

const (
	routeLabel         = "nori.proxy-target"
	routerPort         = 8080
	routerMarker       = "wget -q -T 1 -O - http://127.0.0.1:8081/"
	routerDrainSeconds = 10
)

var backendAliasPattern = regexp.MustCompile(`^nori-[0-9]+-backend-[a-z2-7]{26}$`)

func configureRolloutCandidate(spec *docker.ManagedContainerSpec, plan deploytemplate.Plan) string {
	alias := fmt.Sprintf("nori-%d-backend-%s", plan.ServiceID, strings.ToLower(rand.Text()[:26]))
	spec.Labels[routeLabel] = alias
	spec.NetworkAliases = map[string]string{plan.ExternalNetwork: alias}
	return alias
}

func (e *Executor) prepareRouter(ctx context.Context, plan deploytemplate.Plan, preflight *templatePreflight) (bool, error) {
	name := fmt.Sprintf("nori-%d-router", plan.ServiceID)
	router, err := e.managed.InspectContainer(ctx, name)
	if errors.Is(err, docker.ErrManagedNotFound) {
		if plan.BlueGreen() {
			if err := e.managed.Pull(ctx, plan.Router.Image); err != nil {
				return false, fmt.Errorf("pull blue-green proxy image: %w", err)
			}
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect blue-green proxy: %w", err)
	}
	if !hasTemplateContainerLabels(router.Labels, plan.AppCurrent.Labels, "router") {
		if !plan.BlueGreen() {
			return false, nil
		}
		return false, fmt.Errorf("blue-green proxy %q has conflicting ownership", name)
	}
	if !plan.BlueGreen() {
		return false, errors.New("an existing blue-green proxy still owns the public route; remove it during a maintenance window before deploying without blue-green routing")
	}
	host, _ := containerEnvironmentValue(router.Env, "VIRTUAL_HOST")
	if host != plan.Proxy.Domain || !slices.Contains(router.Networks, plan.ExternalNetwork) {
		return false, errors.New("blue-green proxy domain or network changed; remove the existing proxy during a maintenance window before deploying")
	}
	certHost, _ := containerEnvironmentValue(router.Env, "LETSENCRYPT_HOST")
	expectedCertHost := ""
	if plan.Proxy.ACMECompanion {
		expectedCertHost = plan.Proxy.Domain
	}
	if certHost != expectedCertHost {
		return false, errors.New("blue-green proxy acme-companion settings changed; remove the existing proxy during a maintenance window before deploying")
	}
	if router.State != "running" {
		if err := e.managed.StartContainer(ctx, router.Name); err != nil {
			return false, fmt.Errorf("restart blue-green proxy: %w", err)
		}
	}

	// A process may have exited after committing the configuration but before
	// reloading nginx or renaming the now-live candidate. Finish that handoff
	// before touching any existing application container.
	ready := `target=$(sed -n 's/^# nori-target: //p' /etc/nginx/nori.conf)
test -n "$target"
for i in $(seq 1 5); do
    if route=$( ` + routerMarker + ` ); then break; fi
    sleep 1
done
test -n "$route"
master=$(cat /var/run/nori-nginx.pid)
if [ "$route" != "$target" ]; then
    nginx -t -c /etc/nginx/nori.conf
    kill -HUP "$master"
fi
for i in $(seq 1 16); do
    active=$(wget -q -T 1 -O - http://127.0.0.1:8081/worker || true)
    set -- $(cat "/proc/$master/task/$master/children")
    if [ -n "$active" ] && [ "$( ` + routerMarker + ` )" = "$target" ] &&
        [ "$#" -eq 1 ] && [ "$1" = "$active" ]; then
        exit 0
    fi
    sleep 1
done
exit 1`
	if err := e.probeRouter(ctx, plan.Router.Name, ready); err != nil {
		return false, fmt.Errorf("verify committed blue-green route: %w", err)
	}

	if preflight.current && e.routerServes(ctx, plan, plan.AppCurrent.Name) {
		return true, nil
	}
	if preflight.candidate && e.routerServes(ctx, plan, plan.AppCandidate.Name) {
		if err := promoteCandidate(ctx, e.managed, plan, *preflight); err != nil {
			return false, fmt.Errorf("finish interrupted blue-green promotion: %w", err)
		}
		preflight.rollback = preflight.rollback || preflight.current
		preflight.current = true
		preflight.candidate = false
		return true, nil
	}
	if !preflight.current && !preflight.candidate {
		return true, nil
	}
	return false, errors.New("blue-green proxy does not point to the current or candidate application; existing containers were preserved")
}

func (e *Executor) routerServes(ctx context.Context, plan deploytemplate.Plan, name string) bool {
	app, err := e.managed.InspectContainer(ctx, name)
	if err != nil {
		return false
	}
	alias := app.Labels[routeLabel]
	if !backendAliasPattern.MatchString(alias) {
		return false
	}
	return e.probeRouter(ctx, plan.Router.Name, `[ "$( `+routerMarker+` )" = `+alias+` ]`) == nil
}

func (e *Executor) probeRouter(ctx context.Context, name, command string) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	return e.managed.RunProbe(ctx, docker.ManagedProbe{Container: name, Command: command})
}

func (e *Executor) checkRouterReachability(ctx context.Context, plan deploytemplate.Plan, alias string, exists bool) error {
	probe := docker.ManagedProbe{Command: fmt.Sprintf("nc -z -w 2 %s %d", alias, plan.InternalPort)}
	if exists {
		probe.Container = plan.Router.Name
	} else {
		probe.Image = plan.Router.Image
		probe.Network = plan.ExternalNetwork
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return e.managed.RunProbe(ctx, probe)
}

func (e *Executor) switchRouter(ctx context.Context, plan deploytemplate.Plan, alias string, exists bool) error {
	config := routerConfiguration(alias, plan.InternalPort)
	serveTarget := `[ "$( ` + routerMarker + ` )" = ` + alias + ` ]`
	if !exists {
		command := `if [ ! -f /etc/nginx/nori.conf ]; then
` + config + `
    mv /etc/nginx/nori-next.conf /etc/nginx/nori.conf
fi
exec nginx -c /etc/nginx/nori.conf -g 'daemon off;'`
		spec := docker.ManagedContainerSpec{
			Name: plan.Router.Name, Image: plan.Router.Image, Labels: plan.Router.Labels,
			Networks: []string{plan.ExternalNetwork}, ExposedPort: routerPort,
			Env:           []string{"VIRTUAL_HOST=" + plan.Proxy.Domain, fmt.Sprintf("VIRTUAL_PORT=%d", routerPort)},
			RestartPolicy: string(deploytemplate.RestartUnlessStopped),
			Command:       []string{"/bin/sh", "-ec", command},
		}
		if plan.Proxy.ACMECompanion {
			spec.Env = append(spec.Env, "LETSENCRYPT_HOST="+plan.Proxy.Domain)
		}
		if err := e.managed.CreateContainer(ctx, spec); err != nil {
			return fmt.Errorf("create blue-green proxy: %w", err)
		}
		if err := e.managed.StartContainer(ctx, spec.Name); err != nil {
			return fmt.Errorf("start blue-green proxy: %w", err)
		}
		command = "for i in $(seq 1 10); do if " + serveTarget + "; then exit 0; fi; sleep 1; done; exit 1"
		// Docker exec may race the transition from container start to nginx
		// serving its control socket. Retry with a bounded deadline.
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		for {
			if err := e.probeRouter(ctx, spec.Name, command); err == nil {
				return nil
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("wait for blue-green proxy: %w", ctx.Err())
			case <-time.After(250 * time.Millisecond):
			}
		}
	}

	// A same-filesystem rename commits the validated configuration for restart.
	command := config + `
nginx -t -c /etc/nginx/nori-next.conf
master=$(cat /var/run/nori-nginx.pid)
old_workers=$(cat "/proc/$master/task/$master/children")
mv /etc/nginx/nori-next.conf /etc/nginx/nori.conf
kill -HUP "$master"
for i in $(seq 1 16); do
    draining=no
    for pid in $old_workers; do
        if kill -0 "$pid" 2>/dev/null; then draining=yes; fi
    done
    if [ "$draining" = no ] && ` + serveTarget + `; then exit 0; fi
    sleep 1
done
exit 1`
	return e.probeRouter(ctx, plan.Router.Name, command)
}

func (e *Executor) retireRolloutBackend(ctx context.Context, plan deploytemplate.Plan, output io.Writer) error {
	old, err := e.managed.InspectContainer(ctx, plan.AppRollback.Name)
	if err != nil {
		return err
	}
	// The first migration overlaps the legacy backend with the new router
	// while docker-gen observes the router start and reloads the edge proxy.
	if host, _ := containerEnvironmentValue(old.Env, "VIRTUAL_HOST"); host != "" {
		fmt.Fprintln(output, "Allowing nginx-proxy to discover the new router before retiring the legacy backend")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(routerDrainSeconds * time.Second):
		}
	}
	return e.managed.RemoveContainer(ctx, plan.AppRollback.Name)
}

// The control endpoint is loopback-only. Its response is generated by the
// serving nginx worker, so a signal alone cannot pass the cutover check.
func routerConfiguration(alias string, appPort int) string {
	return fmt.Sprintf(`resolver=$(awk '$1 == "nameserver" { print $2; exit }' /etc/resolv.conf)
case "$resolver" in
    ""|*[!0-9a-fA-F:.]*) exit 1 ;;
    *:*) resolver="[$resolver]" ;;
esac
cat >/etc/nginx/nori-next.conf <<EOF
# nori-target: %[1]s
pid /var/run/nori-nginx.pid;
worker_processes 1;
worker_shutdown_timeout %[4]ds;
error_log /dev/stderr warn;
events { worker_connections 1024; }
http {
    access_log /dev/stdout;
    server_tokens off;
    resolver $resolver valid=5s;
    resolver_timeout 2s;

    map \$http_upgrade \$connection_upgrade {
        default upgrade;
        '' close;
    }
    map \$http_x_forwarded_proto \$forwarded_proto {
        default \$http_x_forwarded_proto;
        '' \$scheme;
    }

    server {
        listen 127.0.0.1:8081;
        location = /worker { return 200 "\$pid"; }
        location / { return 200 "%[1]s"; }
    }
    server {
        listen %[3]d;
        client_max_body_size 0;
        error_page 502 504 =503 @nori_unavailable;
        location @nori_unavailable {
            default_type text/html;
            add_header Retry-After 10 always;
            add_header Cache-Control "no-store" always;
            return 503 '<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Service temporarily unavailable</title><h1>Service temporarily unavailable</h1><p>Please try again shortly.</p></html>';
        }
        location / {
            set \$backend "%[1]s:%[2]d";
            proxy_pass http://\$backend;
            proxy_http_version 1.1;
            proxy_set_header Host \$http_host;
            proxy_set_header X-Forwarded-Proto \$forwarded_proto;
            proxy_set_header X-Forwarded-For \$proxy_add_x_forwarded_for;
            proxy_set_header Upgrade \$http_upgrade;
            proxy_set_header Connection \$connection_upgrade;
            proxy_connect_timeout 3s;
            proxy_buffering off;
            proxy_request_buffering off;
        }
    }
}
EOF
`, alias, appPort, routerPort, routerDrainSeconds)
}

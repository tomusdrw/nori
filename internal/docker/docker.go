package docker

import (
	"context"
	"fmt"
	"io"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
)

const ServiceLabel = "nori.service"

type Container struct {
	ID     string
	Name   string
	Image  string
	Digest string
	State  string
	// Health is the container health status as reported by Docker.
	// Empty when the image has no HEALTHCHECK or health information is not available.
	// Possible values: "healthy", "unhealthy", "starting". Empty string indicates no health data.
	Health string
	// ExitCode is the exit code from the container's last termination.
	ExitCode int
	// StartedAt is the most recent time Docker started this container. It is
	// intentionally distinct from the container creation timestamp: a
	// restarted container should report its current uptime.
	StartedAt time.Time
	// Labels holds the container's Docker labels.
	Labels map[string]string
	// NetworkIPs maps Docker network name to the container's IP address on that network.
	NetworkIPs map[string]string
}

// DigestForImage returns the digest for the container that runs the same
// repository as image. Tags are intentionally ignored: a digest is the only
// stable comparison between the registry and a running container.
func DigestForImage(containers []Container, image string) string {
	want := repository(image)
	for _, container := range containers {
		// During a managed deployment the router and both app versions can
		// share a repository. The promoted app has a stable name after cutover.
		if container.Labels["nori.template"] == "1" && container.Name != "nori-"+container.Labels["nori.service-id"]+"-app" {
			continue
		}
		if repository(container.Image) == want {
			// A multi-platform index and its platform manifest may both appear in RepoDigests.
			if _, digest, pinned := strings.Cut(container.Image, "@"); pinned && digest != "" {
				return digest
			}
			return container.Digest
		}
	}
	return ""
}

func repository(ref string) string {
	if i := strings.IndexByte(ref, '@'); i >= 0 {
		ref = ref[:i]
	}
	slash := strings.LastIndexByte(ref, '/')
	colon := strings.LastIndexByte(ref, ':')
	if colon > slash {
		return ref[:colon]
	}
	return ref
}

type Client interface {
	ListByService(ctx context.Context, service string) ([]Container, error)
	Logs(ctx context.Context, containerID string, tail int) (io.ReadCloser, error)
	StartByService(ctx context.Context, service string) error
	StopByService(ctx context.Context, service string) error
	ConnectSelfToNetwork(ctx context.Context, selfContainer, networkName string) error
	SelfNetworks(ctx context.Context, selfContainer string) ([]string, error)
	ManagedClient
	ExecClient
}

type realClient struct{ cli *client.Client }

func New(host string) (Client, error) {
	opts := []client.Opt{client.FromEnv, client.WithAPIVersionNegotiation()}
	if host != "" {
		opts = append([]client.Opt{client.WithHost(host)}, opts...)
	}
	cli, err := client.NewClientWithOpts(opts...)
	if err != nil {
		return nil, err
	}
	return &realClient{cli: cli}, nil
}

func (r *realClient) ListByService(ctx context.Context, service string) ([]Container, error) {
	f := filters.NewArgs(filters.Arg("label", fmt.Sprintf("%s=%s", ServiceLabel, service)))
	list, err := r.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
	if err != nil {
		return nil, err
	}
	out := make([]Container, 0, len(list))
	for _, c := range list {
		digest := ""
		if insp, _, err := r.cli.ImageInspectWithRaw(ctx, c.ImageID); err == nil && len(insp.RepoDigests) > 0 {
			if i := strings.Index(insp.RepoDigests[0], "@"); i >= 0 {
				digest = insp.RepoDigests[0][i+1:]
			}
		}
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		startedAt := time.Time{}
		health := ""
		exitCode := 0
		labels := c.Labels
		var networkIPs map[string]string
		if inspect, err := r.cli.ContainerInspect(ctx, c.ID); err == nil {
			if inspect.State != nil {
				// StartedAt is a RFC3339Nano string in container state
				startedAt, _ = time.Parse(time.RFC3339Nano, inspect.State.StartedAt)
				// Health data (optional, may be nil depending on Docker version)
				if inspect.State.Health != nil {
					health = inspect.State.Health.Status
				}
				// Exit code (0 when still running; non-zero on termination / crash)
				exitCode = int(inspect.State.ExitCode)
			}
			if inspect.Config != nil && len(inspect.Config.Labels) > 0 {
				labels = maps.Clone(inspect.Config.Labels)
			}
			if inspect.NetworkSettings != nil && len(inspect.NetworkSettings.Networks) > 0 {
				networkIPs = make(map[string]string, len(inspect.NetworkSettings.Networks))
				for netName, ep := range inspect.NetworkSettings.Networks {
					if ep == nil {
						continue
					}
					if ep.IPAddress != "" {
						networkIPs[netName] = ep.IPAddress
					} else if ep.GlobalIPv6Address != "" {
						networkIPs[netName] = ep.GlobalIPv6Address
					}
				}
			}
		}
		out = append(out, Container{ID: c.ID, Name: name, Image: c.Image, Digest: digest, State: c.State, Health: health, ExitCode: exitCode, StartedAt: startedAt, Labels: labels, NetworkIPs: networkIPs})
	}
	return out, nil
}

func (r *realClient) Logs(ctx context.Context, containerID string, tail int) (io.ReadCloser, error) {
	return r.cli.ContainerLogs(ctx, containerID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       strconv.Itoa(tail),
	})
}

func (r *realClient) StartByService(ctx context.Context, service string) error {
	cs, err := r.ListByService(ctx, service)
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.State != "running" {
			if err := r.cli.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *realClient) StopByService(ctx context.Context, service string) error {
	cs, err := r.ListByService(ctx, service)
	if err != nil {
		return err
	}
	for _, c := range cs {
		if c.State == "running" {
			if err := r.cli.ContainerStop(ctx, c.ID, container.StopOptions{}); err != nil {
				return err
			}
		}
	}
	return nil
}

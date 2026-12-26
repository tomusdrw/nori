package docker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/strslice"
	"github.com/docker/docker/errdefs"
)

const (
	OneShotUser        = "1000:1000"
	OneShotMemoryBytes = int64(512 * 1024 * 1024)
	OneShotPidsLimit   = int64(64)
)

var ErrExecTimeout = errors.New("command timed out")

type ExecTarget struct {
	ID      string
	Name    string
	State   string
	Running bool
	User    string
	Labels  map[string]string
}

type ExecRequest struct {
	ContainerID string
	User        string
	Command     []string
	OutputLimit int
	Lookahead   int
}

type OneShotRequest struct {
	ServiceName string
	Image       string
	Command     []string
	OutputLimit int
	Lookahead   int
}

type ExecResult struct {
	ExitCode      int
	Stdout        string
	StdoutVisible int
	Stderr        string
	StderrVisible int
	Truncated     bool
	Duration      time.Duration
}

type ExecClient interface {
	InspectContainerForExec(ctx context.Context, ref string) (ExecTarget, error)
	ExecContainer(ctx context.Context, req ExecRequest) (ExecResult, error)
	ImageExistsLocally(ctx context.Context, image string) (bool, error)
	RunOneShot(ctx context.Context, req OneShotRequest) (ExecResult, error)
}

// DemuxStreamsBounded decodes Docker's multiplexed 8-byte framed stdout/stderr
// stream without allocating from untrusted frame lengths. totalLimit bounds
// the combined visible bytes across stdout and stderr; after that budget is
// exhausted, up to lookahead extra bytes are retained per stream strictly for
// boundary-spanning secret redaction and remaining bytes are discarded.
func DemuxStreamsBounded(src io.Reader, totalLimit, lookahead int) (stdout string, stdoutVis int, stderr string, stderrVis int, truncated bool, err error) {
	if totalLimit < 0 {
		totalLimit = 0
	}
	if lookahead < 0 {
		lookahead = 0
	}
	var stdoutBuf, stderrBuf strings.Builder
	var stdoutExtra, stderrExtra int

	for {
		var h [8]byte
		_, err := io.ReadFull(src, h[:])
		if err == io.EOF {
			return stdoutBuf.String(), stdoutVis, stderrBuf.String(), stderrVis, truncated, nil
		}
		if err != nil {
			return stdoutBuf.String(), stdoutVis, stderrBuf.String(), stderrVis, truncated, err
		}
		if h[0] > 3 || h[1] != 0 || h[2] != 0 || h[3] != 0 {
			return stdoutBuf.String(), stdoutVis, stderrBuf.String(), stderrVis, truncated, errors.New("invalid Docker stream header")
		}
		frameLen := int64(binary.BigEndian.Uint32(h[4:]))
		if h[0] == 3 {
			msgLen := min(frameLen, 4096)
			msg, readErr := io.ReadAll(io.LimitReader(src, msgLen))
			if readErr != nil {
				return stdoutBuf.String(), stdoutVis, stderrBuf.String(), stderrVis, truncated, readErr
			}
			return stdoutBuf.String(), stdoutVis, stderrBuf.String(), stderrVis, truncated, fmt.Errorf("docker stream error: %s", strings.TrimSpace(string(msg)))
		}

		var dst *strings.Builder
		var vis, extra *int
		if h[0] == 2 {
			dst, vis, extra = &stderrBuf, &stderrVis, &stderrExtra
		} else {
			dst, vis, extra = &stdoutBuf, &stdoutVis, &stdoutExtra
		}

		remaining := frameLen
		visBudget := int64(totalLimit - (stdoutVis + stderrVis))
		if remaining > 0 && visBudget > 0 {
			n := min(remaining, visBudget)
			written, copyErr := io.CopyN(dst, src, n)
			*vis += int(written)
			remaining -= written
			if copyErr != nil {
				return stdoutBuf.String(), stdoutVis, stderrBuf.String(), stderrVis, truncated, copyErr
			}
		}
		if remaining > 0 {
			truncated = true
			extraBudget := int64(lookahead - *extra)
			if extraBudget > 0 {
				n := min(remaining, extraBudget)
				written, copyErr := io.CopyN(dst, src, n)
				*extra += int(written)
				remaining -= written
				if copyErr != nil {
					return stdoutBuf.String(), stdoutVis, stderrBuf.String(), stderrVis, truncated, copyErr
				}
			}
		}
		if remaining > 0 {
			if _, copyErr := io.CopyN(io.Discard, src, remaining); copyErr != nil {
				return stdoutBuf.String(), stdoutVis, stderrBuf.String(), stderrVis, truncated, copyErr
			}
		}
	}
}

func (r *realClient) InspectContainerForExec(ctx context.Context, ref string) (ExecTarget, error) {
	inspect, err := r.cli.ContainerInspect(ctx, ref)
	if err != nil {
		return ExecTarget{}, managedError(err)
	}
	if inspect.Config == nil {
		return ExecTarget{}, fmt.Errorf("container %q has no configuration", ref)
	}
	state := "created"
	running := false
	if inspect.State != nil {
		if inspect.State.Status != "" {
			state = inspect.State.Status
		} else if inspect.State.Running {
			state = "running"
		}
		running = inspect.State.Running && !inspect.State.Paused && !inspect.State.Restarting
	}
	return ExecTarget{
		ID:      inspect.ID,
		Name:    strings.TrimPrefix(inspect.Name, "/"),
		State:   state,
		Running: running,
		User:    inspect.Config.User,
		Labels:  maps.Clone(inspect.Config.Labels),
	}, nil
}

type streamOutcome struct {
	stdout    string
	stdoutVis int
	stderr    string
	stderrVis int
	truncated bool
	err       error
}

func (r *realClient) ExecContainer(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if len(req.Command) == 0 {
		return ExecResult{}, errors.New("command is required")
	}
	start := time.Now()
	created, err := r.cli.ContainerExecCreate(ctx, req.ContainerID, container.ExecOptions{
		User:         req.User,
		Privileged:   false,
		Tty:          false,
		AttachStdin:  false,
		AttachStdout: true,
		AttachStderr: true,
		Env:          nil,
		WorkingDir:   "",
		Cmd:          append([]string(nil), req.Command...),
	})
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, managedError(err)
	}
	attach, err := r.cli.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{Tty: false})
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, managedError(err)
	}

	done := make(chan streamOutcome, 1)
	go func() {
		out, outVis, errOut, errVis, trunc, readErr := DemuxStreamsBounded(attach.Reader, req.OutputLimit, req.Lookahead)
		done <- streamOutcome{stdout: out, stdoutVis: outVis, stderr: errOut, stderrVis: errVis, truncated: trunc, err: readErr}
	}()

	var res streamOutcome
	select {
	case res = <-done:
		attach.Close()
	case <-ctx.Done():
		if attach.Conn != nil {
			_ = attach.Conn.SetDeadline(time.Now())
		}
		attach.Close()
		<-done
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v (exec process may still be running)", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, ctx.Err()
	}

	if res.err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v (exec process may still be running)", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, res.err
	}

	exitCode, err := waitForExecExitCode(ctx, func(ctx context.Context) (container.ExecInspect, error) {
		return r.cli.ContainerExecInspect(ctx, created.ID)
	})
	if err != nil {
		return ExecResult{Duration: time.Since(start)}, err
	}
	return ExecResult{
		ExitCode:      exitCode,
		Stdout:        res.stdout,
		StdoutVisible: res.stdoutVis,
		Stderr:        res.stderr,
		StderrVisible: res.stderrVis,
		Truncated:     res.truncated,
		Duration:      time.Since(start),
	}, nil
}

func waitForExecExitCode(ctx context.Context, inspect func(context.Context) (container.ExecInspect, error)) (int, error) {
	for {
		result, err := inspect(ctx)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return -1, fmt.Errorf("%w: %v (exec process may still be running)", ErrExecTimeout, ctx.Err())
			}
			return -1, managedError(err)
		}
		if !result.Running {
			return result.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return -1, fmt.Errorf("%w: %v (exec process may still be running)", ErrExecTimeout, ctx.Err())
			}
			return -1, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (r *realClient) ImageExistsLocally(ctx context.Context, imageRef string) (bool, error) {
	_, err := r.cli.ImageInspect(ctx, imageRef)
	if err == nil {
		return true, nil
	}
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

func (r *realClient) RunOneShot(ctx context.Context, req OneShotRequest) (ExecResult, error) {
	if len(req.Command) == 0 {
		return ExecResult{}, errors.New("command is required")
	}
	start := time.Now()
	pidsLimit := OneShotPidsLimit
	cmdArgs := strslice.StrSlice{}
	if len(req.Command) > 1 {
		cmdArgs = append(strslice.StrSlice(nil), req.Command[1:]...)
	}
	cfg := &container.Config{
		Image:           req.Image,
		Entrypoint:      strslice.StrSlice{req.Command[0]},
		Cmd:             cmdArgs,
		User:            OneShotUser,
		Env:             nil,
		Tty:             false,
		OpenStdin:       false,
		AttachStdin:     false,
		AttachStdout:    true,
		AttachStderr:    true,
		NetworkDisabled: true,
		// Intentionally omit nori.service so ListByService and the outage monitor
		// never treat ephemeral one-shot containers as part of the live service.
		Labels: map[string]string{
			"nori.managed":          "true",
			"nori.role":             "one-shot",
			"nori.one-shot-service": req.ServiceName,
		},
	}
	img, err := r.cli.ImageInspect(ctx, req.Image)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, managedError(err)
	}
	var maskedMounts []mount.Mount
	if img.Config != nil && len(img.Config.Volumes) > 0 {
		targets := make([]string, 0, len(img.Config.Volumes))
		for target := range img.Config.Volumes {
			if target != "" {
				targets = append(targets, target)
			}
		}
		sort.Strings(targets)
		maskedMounts = make([]mount.Mount, 0, len(targets))
		for _, target := range targets {
			maskedMounts = append(maskedMounts, mount.Mount{
				Type:     mount.TypeTmpfs,
				Target:   target,
				ReadOnly: true,
				TmpfsOptions: &mount.TmpfsOptions{
					SizeBytes: 1024,
				},
			})
		}
	}
	hostCfg := &container.HostConfig{
		NetworkMode:    "none",
		ReadonlyRootfs: true,
		CapDrop:        strslice.StrSlice{"ALL"},
		SecurityOpt:    []string{"no-new-privileges"},
		Privileged:     false,
		Mounts:         maskedMounts,
		Binds:          nil,
		Tmpfs:          nil,
		Resources: container.Resources{
			Memory:    OneShotMemoryBytes,
			PidsLimit: &pidsLimit,
		},
	}
	created, err := r.cli.ContainerCreate(ctx, cfg, hostCfg, nil, nil, "")
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, managedError(err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = r.cli.ContainerRemove(cleanupCtx, created.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	}()

	attach, err := r.cli.ContainerAttach(ctx, created.ID, container.AttachOptions{
		Stream: true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, managedError(err)
	}

	done := make(chan streamOutcome, 1)
	go func() {
		out, outVis, errOut, errVis, trunc, readErr := DemuxStreamsBounded(attach.Reader, req.OutputLimit, req.Lookahead)
		done <- streamOutcome{stdout: out, stdoutVis: outVis, stderr: errOut, stderrVis: errVis, truncated: trunc, err: readErr}
	}()

	abort := func() {
		if attach.Conn != nil {
			_ = attach.Conn.SetDeadline(time.Now())
		}
		attach.Close()
		killCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.cli.ContainerKill(killCtx, created.ID, "SIGKILL")
		<-done
	}

	if err := r.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		if attach.Conn != nil {
			_ = attach.Conn.SetDeadline(time.Now())
		}
		attach.Close()
		<-done
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, managedError(err)
	}

	// Wait only after ContainerStart; WaitConditionNotRunning returns immediately
	// if called while the container is still in the created state. Drain the
	// wait channels if we exit early so the Docker SDK's unbuffered result
	// send cannot leak its goroutine.
	waitCtx, waitCancel := context.WithCancel(ctx)
	waitCh, errCh := r.cli.ContainerWait(waitCtx, created.ID, container.WaitConditionNotRunning)
	waitConsumed := false
	defer func() {
		waitCancel()
		if !waitConsumed {
			go func() {
				select {
				case <-waitCh:
				case <-errCh:
				}
			}()
		}
	}()
	var waitResp container.WaitResponse
	select {
	case waitResp = <-waitCh:
		waitConsumed = true
	case err, ok := <-errCh:
		waitConsumed = true
		abort()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		if ok && err != nil {
			return ExecResult{Duration: time.Since(start)}, managedError(err)
		}
		return ExecResult{Duration: time.Since(start)}, errors.New("one-shot container did not report an exit status")
	case <-ctx.Done():
		abort()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, ctx.Err()
	}

	var res streamOutcome
	select {
	case res = <-done:
		attach.Close()
	case <-ctx.Done():
		abort()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ExecResult{Duration: time.Since(start)}, fmt.Errorf("%w: %v", ErrExecTimeout, ctx.Err())
		}
		return ExecResult{Duration: time.Since(start)}, ctx.Err()
	}

	if waitResp.Error != nil {
		msg := strings.TrimSpace(waitResp.Error.Message)
		if msg == "" {
			msg = "container wait failed"
		}
		return ExecResult{Duration: time.Since(start)}, errors.New(msg)
	}
	if res.err != nil {
		return ExecResult{Duration: time.Since(start)}, res.err
	}
	return ExecResult{
		ExitCode:      int(waitResp.StatusCode),
		Stdout:        res.stdout,
		StdoutVisible: res.stdoutVis,
		Stderr:        res.stderr,
		StderrVisible: res.stderrVis,
		Truncated:     res.truncated,
		Duration:      time.Since(start),
	}, nil
}

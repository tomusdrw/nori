package docker

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
)

type Fake struct {
	Containers map[string][]Container
	Err        error
	LogData    map[string]string

	ManagedContainers map[string]ManagedContainer
	Networks          map[string]ManagedResource
	InternalNetworks  map[string]bool
	SelfAttached      map[string][]string
	Volumes           map[string]ManagedResource
	Operations        []string
	ManagedErr        error
	HealthErr         error

	ExecTargets     map[string]ExecTarget
	LocalImages     map[string]bool
	ExecFunc        func(context.Context, ExecRequest) (ExecResult, error)
	ExecResult      ExecResult
	ExecErr         error
	ExecRequests    []ExecRequest
	OneShotFunc     func(context.Context, OneShotRequest) (ExecResult, error)
	OneShotResult   ExecResult
	OneShotErr      error
	OneShotRequests []OneShotRequest
}

func (f *Fake) EnsurePublishNetwork(_ context.Context, name string) error {
	if err := f.managedFailure(); err != nil {
		return err
	}
	if f.InternalNetworks[name] {
		return fmt.Errorf("publish network %q must not be internal", name)
	}
	if f.Networks == nil {
		f.Networks = map[string]ManagedResource{}
	}
	if _, exists := f.Networks[name]; !exists {
		f.Networks[name] = ManagedResource{
			Name:   name,
			Labels: map[string]string{"nori.managed": "true", "nori.role": "publish"},
		}
	}
	f.Operations = append(f.Operations, "ensure publish network "+name)
	return nil
}

func (f *Fake) ConnectSelfToNetwork(_ context.Context, selfContainer, networkName string) error {
	if err := f.managedFailure(); err != nil {
		return err
	}
	if selfContainer == "" {
		return nil
	}
	if f.SelfAttached == nil {
		f.SelfAttached = map[string][]string{}
	}
	for _, existing := range f.SelfAttached[selfContainer] {
		if existing == networkName {
			return nil
		}
	}
	f.SelfAttached[selfContainer] = append(f.SelfAttached[selfContainer], networkName)
	f.Operations = append(f.Operations, "connect "+selfContainer+" to "+networkName)
	return nil
}

func (f *Fake) SelfNetworks(_ context.Context, selfContainer string) ([]string, error) {
	if err := f.managedFailure(); err != nil {
		return nil, err
	}
	if selfContainer == "" {
		return nil, nil
	}
	nets := append([]string(nil), f.SelfAttached[selfContainer]...)
	sort.Strings(nets)
	return nets, nil
}

func (f *Fake) ListByService(ctx context.Context, service string) ([]Container, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	return f.Containers[service], nil
}

func (f *Fake) Logs(ctx context.Context, containerID string, tail int) (io.ReadCloser, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	data := f.LogData[containerID]
	return io.NopCloser(strings.NewReader(data)), nil
}

func (f *Fake) StartByService(ctx context.Context, service string) error {
	if f.Err != nil {
		return f.Err
	}
	cs := f.Containers[service]
	for i := range cs {
		cs[i].State = "running"
	}
	f.Containers[service] = cs
	return nil
}

func (f *Fake) StopByService(ctx context.Context, service string) error {
	if f.Err != nil {
		return f.Err
	}
	cs := f.Containers[service]
	for i := range cs {
		cs[i].State = "exited"
	}
	f.Containers[service] = cs
	return nil
}

func (f *Fake) InspectContainerForExec(_ context.Context, ref string) (ExecTarget, error) {
	if f.Err != nil {
		return ExecTarget{}, f.Err
	}
	if target, ok := f.ExecTargets[ref]; ok {
		return target, nil
	}
	for _, target := range f.ExecTargets {
		if target.Name == ref || target.ID == ref || (len(ref) >= 12 && strings.HasPrefix(target.ID, ref)) {
			return target, nil
		}
	}
	return ExecTarget{}, fmt.Errorf("%w: container %s", ErrManagedNotFound, ref)
}

func (f *Fake) ExecContainer(ctx context.Context, req ExecRequest) (ExecResult, error) {
	f.ExecRequests = append(f.ExecRequests, req)
	if f.ExecFunc != nil {
		return f.ExecFunc(ctx, req)
	}
	if f.ExecErr != nil {
		return f.ExecResult, f.ExecErr
	}
	res := f.ExecResult
	if res.StdoutVisible == 0 && len(res.Stdout) > 0 {
		res.StdoutVisible = len(res.Stdout)
	}
	if res.StderrVisible == 0 && len(res.Stderr) > 0 {
		res.StderrVisible = len(res.Stderr)
	}
	return res, nil
}

func (f *Fake) ImageExistsLocally(_ context.Context, image string) (bool, error) {
	if f.Err != nil {
		return false, f.Err
	}
	return f.LocalImages[image], nil
}

func (f *Fake) RunOneShot(ctx context.Context, req OneShotRequest) (ExecResult, error) {
	f.OneShotRequests = append(f.OneShotRequests, req)
	if f.OneShotFunc != nil {
		return f.OneShotFunc(ctx, req)
	}
	if f.OneShotErr != nil {
		return f.OneShotResult, f.OneShotErr
	}
	res := f.OneShotResult
	if res.StdoutVisible == 0 && len(res.Stdout) > 0 {
		res.StdoutVisible = len(res.Stdout)
	}
	if res.StderrVisible == 0 && len(res.Stderr) > 0 {
		res.StderrVisible = len(res.Stderr)
	}
	return res, nil
}

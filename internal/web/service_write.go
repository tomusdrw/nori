package web

import (
	"context"
	"errors"
	"log"

	"nori/internal/deploytemplate"
	"nori/internal/store"
)

type environmentMode uint8

const (
	dashboardEnvironment environmentMode = iota
	templateEnvironment
)

// ordinaryWrite carries a transport-neutral ordinary service candidate. The
// adapters keep their own representations, while this path owns validation
// and chooses the matching atomic store operation.
type ordinaryWrite struct {
	Service         *store.Service
	Previous        *store.Service
	Environment     *string
	EnvironmentMode environmentMode
}

type ordinaryValidationError struct{ err error }

func (e *ordinaryValidationError) Error() string { return e.err.Error() }
func (e *ordinaryValidationError) Unwrap() error { return e.err }

func normalizeServicePublishConfig(svc *store.Service) error {
	if !svc.PublishEnabled {
		svc.PublishContainerPort = 0
		svc.PublishPort = nil
		return nil
	}
	if svc.PublishContainerPort == 0 && (svc.DeploymentMode == store.DeploymentModeSingleContainer || svc.DeploymentMode == store.DeploymentModePostgres) {
		cfg, err := deploytemplate.ParseConfig(deploytemplate.Mode(svc.DeploymentMode), svc.TemplateConfig)
		if err == nil && cfg.InternalPort > 0 {
			svc.PublishContainerPort = cfg.InternalPort
		}
	}
	if svc.PublishContainerPort < 1 || svc.PublishContainerPort > 65535 {
		return errors.New("publish container port must be between 1 and 65535")
	}
	return nil
}

func (s *Server) saveOrdinaryService(ctx context.Context, write ordinaryWrite) (*store.Service, error) {
	if write.Service == nil {
		return nil, errors.New("service configuration is required")
	}
	if write.Service.IsSelf {
		return nil, errors.New("managed self-service must use its launcher workflow")
	}
	if err := normalizeServicePublishConfig(write.Service); err != nil {
		return nil, &ordinaryValidationError{err: err}
	}
	if err := validateOrdinaryService(ctx, write.Service, write.Environment, write.EnvironmentMode == templateEnvironment, write.Previous == nil); err != nil {
		return nil, &ordinaryValidationError{err: err}
	}
	var err error
	if write.EnvironmentMode == templateEnvironment {
		err = s.store.SaveServiceConfigTemplate(ctx, write.Service, write.Environment, write.Previous)
	} else {
		err = s.store.SaveServiceConfig(ctx, write.Service, write.Environment, write.Previous)
	}
	if err != nil {
		if errors.Is(err, store.ErrPublishPoolDisabled) || errors.Is(err, store.ErrPublishPoolExhausted) {
			return nil, &ordinaryValidationError{err: err}
		}
		return nil, err
	}
	s.reconcilePublish(ctx)
	return write.Service, nil
}

func (s *Server) reconcilePublish(ctx context.Context) {
	if s.publisher == nil {
		return
	}
	if err := s.publisher.Reconcile(ctx); err != nil {
		log.Printf("publish: reconcile failed: %v", err)
	}
}

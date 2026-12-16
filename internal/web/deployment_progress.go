package web

import (
	"context"
	"time"

	"nori/internal/executor"
	"nori/internal/store"
)

type deploymentProgressView struct {
	ID           int64
	ServiceName  string
	RollbackOf   int64
	Rollback     rollbackAction
	TargetDigest string
	Status       string
	Log          string
	Elapsed      string
	Explanation  string
	Poll         bool
}

func (s *Server) deploymentProgress(ctx context.Context, d *store.Deployment, fullPage bool) deploymentProgressView {
	active := d.Status == store.DeployRunning && s.executor != nil && s.executor.DeploymentActive(d.ID)
	if d.Status == store.DeployRunning && !active {
		// Completion can be persisted between the initial read and the activity check.
		if latest, err := s.store.GetDeployment(ctx, d.ID); err == nil {
			d = latest
		}
	}
	view := deploymentProgressView{ID: d.ID, Status: d.Status, Log: d.Log, RollbackOf: d.RollbackOf, TargetDigest: d.TargetDigest}
	var end time.Time
	switch {
	case d.Status == store.DeployPending:
		view.Poll = true
		view.Explanation = "Waiting for the deployment to start."
	case d.Status == store.DeployRunning:
		view.Poll = true
		if active {
			end = time.Now()
			if view.Log == "" {
				view.Explanation = "Output will appear when the run finishes."
			}
		} else {
			view.Status = "unconfirmed"
			view.Explanation = "Nori can’t confirm this run is still active."
		}
	case d.FinishedAt != nil:
		end = *d.FinishedAt
	}
	if !end.IsZero() {
		view.Elapsed = max(0, end.Sub(d.StartedAt)).Truncate(time.Second).String()
	}
	// A live log refresh only needs the service when it can offer recovery.
	if fullPage || d.Status == store.DeployFailed {
		if svc, err := s.store.GetService(ctx, d.ServiceID); err == nil {
			view.ServiceName = svc.Name
			if d.Status == store.DeployFailed {
				view.Rollback = s.failedDeploymentRollback(ctx, svc, d.ID)
			}
		}
	}
	return view
}

// Never offer recovery from an obsolete failure over a more recent run.
func (s *Server) failedDeploymentRollback(ctx context.Context, svc *store.Service, failedID int64) rollbackAction {
	recent, err := s.store.ListDeploymentSummaries(ctx, svc.ID, 1)
	if err != nil || len(recent) == 0 || recent[0].ID != failedID {
		return rollbackAction{}
	}
	target, err := executor.PreviousImage(ctx, s.store, svc, recent)
	if err != nil || target == nil {
		return rollbackAction{}
	}
	return newRollbackAction(svc, target)
}

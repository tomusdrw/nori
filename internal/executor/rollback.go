package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/distribution/reference"

	"nori/internal/store"
)

var (
	ErrRollbackTarget      = errors.New("select a previous successful image of this service from the current repository")
	ErrRollbackEnvironment = errors.New("remove the image variable from the service environment before rollback")
)

// Only a successful latest run excludes its digest. A failed redeploy may
// have removed the container, so retrying the same image can be necessary.
func excludedDigest(latest *store.Deployment) string {
	if latest.Status == store.DeploySuccess {
		return latest.TargetDigest
	}
	return ""
}

func supportsRollback(svc *store.Service) bool {
	return !svc.IsSelf && svc.DeploymentMode != store.DeploymentModeManualScript && svc.WatchedImage != ""
}

// RollbackImage is shared by the dashboard, MCP and execution. Legacy history
// only has a digest, so resolve it against the current image repository.
func RollbackImage(svc *store.Service, d, latest *store.Deployment) string {
	if !supportsRollback(svc) || d.ServiceID != svc.ID || d.Status != store.DeploySuccess ||
		d.TargetDigest == "" || d.TargetDigest == excludedDigest(latest) {
		return ""
	}
	image := pinnedImage(svc.WatchedImage, d.TargetDigest)
	if d.TargetImage != "" && d.TargetImage != image {
		return ""
	}
	if _, err := reference.Parse(image); err != nil {
		return ""
	}
	return image
}

// PreviousImage uses the same newest-first history as the visible actions.
// Keep looking beyond that window when retries have hidden the last good image.
func PreviousImage(ctx context.Context, st *store.Store, svc *store.Service, recent []*store.Deployment) (*store.Deployment, error) {
	if len(recent) == 0 || !supportsRollback(svc) {
		return nil, nil
	}
	matches := func(d *store.Deployment) bool { return RollbackImage(svc, d, recent[0]) != "" }
	for _, d := range recent {
		if matches(d) {
			return d, nil
		}
	}
	return st.FindEarlierSuccess(ctx, recent[len(recent)-1], excludedDigest(recent[0]), matches)
}

func (e *Executor) Rollback(ctx context.Context, serviceID, deploymentID int64) (int64, error) {
	return e.deploy(ctx, serviceID, store.TriggerRollback, deploymentID)
}

// Called after acquiring the service lock. Recheck even a previously offered
// target because a newer deployment may have completed since the page loaded.
func (e *Executor) rollbackTarget(ctx context.Context, svc *store.Service, id int64) (digest, image string, err error) {
	source, err := e.store.GetDeploymentWithLogLimit(ctx, id, 0)
	if errors.Is(err, store.ErrNotFound) {
		return "", "", ErrRollbackTarget
	}
	if err != nil {
		return "", "", err
	}
	recent, err := e.store.ListDeploymentSummaries(ctx, svc.ID, 1)
	if err != nil {
		return "", "", err
	}
	if len(recent) == 0 {
		return "", "", ErrRollbackTarget
	}
	image = RollbackImage(svc, source, recent[0])
	if image == "" {
		return "", "", ErrRollbackTarget
	}
	return source.TargetDigest, image, nil
}

// Custom scripts inherit dotenv keys directly. Template variables go into the
// application container and cannot override the image used by Docker.
func validateRollbackEnvironment(svc *store.Service, fileEnv []string) error {
	if svc.DeploymentMode != store.DeploymentModeCustom && svc.DeploymentMode != "" {
		return nil
	}
	for _, entry := range fileEnv {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "IMAGE", "TARGET_IMAGE", "TARGET_DIGEST":
			return fmt.Errorf("%s overrides the rollback target. %w", key, ErrRollbackEnvironment)
		}
	}
	return nil
}

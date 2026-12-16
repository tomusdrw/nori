package web

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"nori/internal/executor"
	"nori/internal/store"
)

func deploymentView(d *store.Deployment) DeploymentView {
	return DeploymentView{
		ID: d.ID, Trigger: d.Trigger, TargetDigest: d.TargetDigest, RollbackOf: d.RollbackOf,
		Status: d.Status, StartedAt: d.StartedAt.Format(time.RFC3339),
	}
}

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	svc, err := s.getServiceByName(w, r)
	if err != nil {
		return
	}
	source, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || source <= 0 {
		http.Error(w, "Invalid deployment ID", http.StatusBadRequest)
		return
	}
	id, err := s.executor.Rollback(r.Context(), svc.ID, source)
	if err != nil {
		err = rollbackError(err)
		log.Printf("rollback: %q to #%d could not start: %v", svc.Name, source, err)
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/deployments/%d", id), http.StatusSeeOther)
}

// Script and dotenv validation errors may contain private configuration.
func rollbackError(err error) error {
	if errors.Is(err, executor.ErrRollbackTarget) || errors.Is(err, executor.ErrRollbackEnvironment) || errors.Is(err, executor.ErrServiceBusy) {
		return err
	}
	return errors.New("rollback could not start. Check the current deployment configuration and service operations")
}

type rollbackAction struct {
	ServiceName  string
	ID           int64
	Confirmation string
}

func newRollbackAction(svc *store.Service, d *store.Deployment) rollbackAction {
	message := fmt.Sprintf("Roll back %s to deployment #%d (%s)?", svc.Name, d.ID, shortDigest(d.TargetDigest))
	message += "\n\nThis runs the current deployment configuration and environment. It does not restore databases or volumes."
	if svc.DeploymentMode == store.DeploymentModeCustom {
		message += " Your script must use the image supplied by Nori."
	}
	if svc.ManuallyStopped {
		message += "\nMonitoring will resume."
	}
	message += "\nAutomatic deployments will pause until the next successful manual deployment."
	return rollbackAction{ServiceName: svc.Name, ID: d.ID, Confirmation: message}
}

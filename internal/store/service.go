package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var ErrNotFound = errors.New("not found")

var ErrTemplateDatabaseMigrationRequired = errors.New("template database identity changed; migrate data before redeploying")

const (
	SelfServiceName  = "nori"
	SelfDeployScript = `docker run --rm -d \
  -v "${NORI_DOCKER_SOCKET:-/var/run/docker.sock}:/var/run/docker.sock" \
  -v "$NORI_CONFIG_VOLUME:/config" \
  -e NORI_AUTO_UPDATE_NOTICE \
  "$NORI_SELF_IMAGE@$TARGET_DIGEST" \
  update --target-digest "$TARGET_DIGEST"`
)

// The latest successful deployment determines the rollback pause. Failed or
// interrupted attempts must not silently resume automatic deployment.
const serviceColumns = `id,name,description,icon_url,watched_image,policy,cron_expr,deploy_script,health_url,is_self,deployment_mode,template_config,config_version,publish_enabled,publish_container_port,publish_port,publish_require_auth,created_at,updated_at,manually_stopped,
	COALESCE((SELECT trigger='rollback' FROM deployment WHERE service_id=service.id AND status='success' ORDER BY id DESC LIMIT 1),0),
	COALESCE((SELECT g.name FROM service_group_member m JOIN service_group g ON g.id = m.group_id WHERE m.service_id = service.id), '` + DefaultServiceGroup + `')`

func (s *Store) CreateService(ctx context.Context, svc *Service) error {
	normalizeDeploymentConfig(svc)
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.preparePublishConfig(ctx, tx, svc, nil); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO service (name, description, icon_url, watched_image, policy, cron_expr, deploy_script, health_url, is_self, deployment_mode, template_config, publish_enabled, publish_container_port, publish_port, publish_require_auth, created_at, updated_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		svc.Name, svc.Description, svc.IconURL, svc.WatchedImage, string(svc.Policy), svc.CronExpr, svc.DeployScript, svc.HealthURL,
		boolToInt(svc.IsSelf), svc.DeploymentMode, svc.TemplateConfig, boolToInt(svc.PublishEnabled), svc.PublishContainerPort, nullableInt(svc.PublishPort), boolToInt(svc.PublishRequireAuth), now.Unix(), now.Unix())
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	group, err := setServiceGroup(ctx, tx, id, svc.Group)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	svc.ID, svc.Group, svc.ConfigVersion = id, group, 1
	svc.CreatedAt, svc.UpdatedAt = now, now
	return nil
}

func (s *Store) GetService(ctx context.Context, id int64) (*Service, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+serviceColumns+`
		 FROM service WHERE id=?`, id)
	return scanService(row)
}

func (s *Store) GetServiceByName(ctx context.Context, name string) (*Service, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+serviceColumns+`
		 FROM service WHERE name=?`, name)
	return scanService(row)
}

func (s *Store) UpdateService(ctx context.Context, svc *Service) error {
	normalizeDeploymentConfig(svc)
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		`UPDATE service SET name=?, description=?, icon_url=?, watched_image=?, policy=?, cron_expr=?, deploy_script=?, health_url=?, is_self=?, deployment_mode=?, template_config=?, publish_enabled=?, publish_container_port=?, publish_port=?, publish_require_auth=?, updated_at=?
		 WHERE id=?`,
		svc.Name, svc.Description, svc.IconURL, svc.WatchedImage, string(svc.Policy), svc.CronExpr, svc.DeployScript, svc.HealthURL,
		boolToInt(svc.IsSelf), svc.DeploymentMode, svc.TemplateConfig, boolToInt(svc.PublishEnabled), svc.PublishContainerPort, nullableInt(svc.PublishPort), boolToInt(svc.PublishRequireAuth), now.Unix(), svc.ID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	group, err := setServiceGroup(ctx, tx, svc.ID, svc.Group)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	svc.Group, svc.UpdatedAt = group, now
	return nil
}

func (s *Store) DeleteService(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM service WHERE id=? AND
		NOT EXISTS(SELECT 1 FROM service_backup WHERE service_id=? AND (status='running' OR resume<>'')) AND
		NOT EXISTS(SELECT 1 FROM backup_restore WHERE service_id=?)`, id, id, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	if _, err := s.GetService(ctx, id); err == nil {
		return errors.New("service has an active backup or an incomplete restore")
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

// GetTemplateState returns the non-secret managed-template state for a
// service. A service has no state until its managed database initialized.
func (s *Store) GetTemplateState(ctx context.Context, serviceID int64) (*TemplateState, error) {
	var state TemplateState
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT service_id,database_identity_fingerprint,updated_at FROM template_state WHERE service_id=?`, serviceID).Scan(&state.ServiceID, &state.DatabaseIdentityFingerprint, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	state.UpdatedAt = time.Unix(updated, 0).UTC()
	return &state, nil
}

// RecordTemplateDatabaseIdentity records the non-secret identity after the
// managed database is ready. Once recorded it cannot change implicitly: a
// different identity requires an explicit data migration outside this path.
func (s *Store) RecordTemplateDatabaseIdentity(ctx context.Context, serviceID int64, fingerprint string) error {
	if fingerprint == "" {
		return errors.New("template database identity fingerprint is required")
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO template_state (service_id,database_identity_fingerprint,updated_at)
		VALUES (?,?,?)
		ON CONFLICT(service_id) DO UPDATE SET updated_at=excluded.updated_at
		WHERE template_state.database_identity_fingerprint=excluded.database_identity_fingerprint`, serviceID, fingerprint, time.Now().UTC().Unix())
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated != 1 {
		return ErrTemplateDatabaseMigrationRequired
	}
	return nil
}

func (s *Store) ListServices(ctx context.Context) ([]*Service, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+serviceColumns+`
		 FROM service ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Service
	for rows.Next() {
		svc, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, svc)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(...any) error }

func normalizeDeploymentConfig(svc *Service) {
	if svc.DeploymentMode == DeploymentModeManualScript {
		svc.WatchedImage = ""
		svc.CronExpr = ""
	}
	if svc.DeploymentMode == "" {
		svc.DeploymentMode = DeploymentModeCustom
	}
	if svc.TemplateConfig == "" {
		svc.TemplateConfig = "{}"
	}
}

func scanService(sc rowScanner) (*Service, error) {
	var svc Service
	var policy string
	var created, updated int64
	var isSelf int
	var healthURL string
	var deploymentMode string
	var templateConfig string
	var configVersion int64
	var publishEnabled int
	var publishContainerPort int
	var publishPort sql.NullInt64
	var publishRequireAuth int
	err := sc.Scan(&svc.ID, &svc.Name, &svc.Description, &svc.IconURL, &svc.WatchedImage, &policy,
		&svc.CronExpr, &svc.DeployScript, &healthURL, &isSelf, &deploymentMode, &templateConfig, &configVersion,
		&publishEnabled, &publishContainerPort, &publishPort, &publishRequireAuth, &created, &updated, &svc.ManuallyStopped, &svc.RollbackActive, &svc.Group)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	svc.Policy = Policy(policy)
	svc.IsSelf = isSelf != 0
	svc.HealthURL = healthURL
	svc.DeploymentMode = DeploymentMode(deploymentMode)
	svc.TemplateConfig = templateConfig
	svc.ConfigVersion = configVersion
	svc.PublishEnabled = publishEnabled != 0
	svc.PublishContainerPort = publishContainerPort
	if publishPort.Valid {
		p := int(publishPort.Int64)
		svc.PublishPort = &p
	}
	svc.PublishRequireAuth = publishRequireAuth != 0
	svc.CreatedAt = time.Unix(created, 0).UTC()
	svc.UpdatedAt = time.Unix(updated, 0).UTC()
	return &svc, nil
}

// GetSelfService returns the launcher-managed service, if this installation
// has one.
func (s *Store) GetSelfService(ctx context.Context) (*Service, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+serviceColumns+`
		 FROM service WHERE is_self=1`)
	return scanService(row)
}

// EnsureSelfService seeds the single managed self-service. Its deployment
// policy remains user-editable; the image and handoff script remain owned by
// the launcher so they cannot drift from the actual bot configuration.
func (s *Store) EnsureSelfService(ctx context.Context, image string) (*Service, error) {
	svc, err := s.GetSelfService(ctx)
	if err == nil {
		svc.Name = SelfServiceName
		svc.WatchedImage = image
		svc.DeployScript = SelfDeployScript
		svc.IsSelf = true
		if err := s.UpdateService(ctx, svc); err != nil {
			return nil, err
		}
		return svc, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if existing, err := s.GetServiceByName(ctx, SelfServiceName); err == nil {
		return nil, fmt.Errorf("service name %q is reserved for self-update (existing service id %d)", SelfServiceName, existing.ID)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	svc = &Service{
		Name:         SelfServiceName,
		WatchedImage: image,
		Policy:       PolicyManual,
		DeployScript: SelfDeployScript,
		IsSelf:       true,
	}
	if err := s.CreateService(ctx, svc); err != nil {
		return nil, err
	}
	return svc, nil
}

func (s *Store) SetManuallyStopped(ctx context.Context, id int64, stopped bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE service SET manually_stopped=? WHERE id=?`, stopped, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

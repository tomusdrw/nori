package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"nori/internal/envfile"
)

var (
	ErrServiceConflict      = errors.New("service configuration changed; read it again and retry")
	ErrPublishPoolDisabled  = errors.New("publish port pool is not configured; set NORI_PUBLISH_PORT_RANGE or run launcher with --publish-ports")
	ErrPublishPoolExhausted = errors.New("publish port pool exhausted; no free ports remain")
)

func nullableInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func (s *Store) preparePublishConfig(ctx context.Context, tx *sql.Tx, svc *Service, previous *Service) error {
	if !svc.PublishEnabled {
		svc.PublishContainerPort = 0
		svc.PublishPort = nil
		return nil
	}
	if svc.IsSelf {
		return errors.New("managed self-service cannot be published through the port pool")
	}
	if svc.PublishContainerPort < 1 || svc.PublishContainerPort > 65535 {
		return errors.New("publish container port must be between 1 and 65535")
	}
	if s.publishPoolStart <= 0 || s.publishPoolEnd < s.publishPoolStart {
		return ErrPublishPoolDisabled
	}
	if svc.ID > 0 {
		var existing sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT publish_port FROM service WHERE id=?`, svc.ID).Scan(&existing); err == nil && existing.Valid {
			port := int(existing.Int64)
			if port >= s.publishPoolStart && port <= s.publishPoolEnd {
				svc.PublishPort = &port
				return nil
			}
		}
	} else if previous != nil && previous.PublishPort != nil {
		existing := *previous.PublishPort
		if existing >= s.publishPoolStart && existing <= s.publishPoolEnd {
			svc.PublishPort = &existing
			return nil
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT publish_port FROM service WHERE publish_port IS NOT NULL AND id<>?`, svc.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	used := make(map[int]struct{})
	for rows.Next() {
		var p int
		if err := rows.Scan(&p); err != nil {
			return err
		}
		used[p] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for port := s.publishPoolStart; port <= s.publishPoolEnd; port++ {
		if _, taken := used[port]; !taken {
			assigned := port
			svc.PublishPort = &assigned
			return nil
		}
	}
	return ErrPublishPoolExhausted
}

// SaveServiceConfig atomically saves service configuration and, when supplied,
// its encrypted environment. Existing names and managed status are immutable;
// updates require the previous configuration to detect concurrent edits.
func (s *Store) SaveServiceConfig(ctx context.Context, svc *Service, env *string, previous *Service) error {
	return s.saveServiceConfig(ctx, svc, env, previous, false, nil)
}

// SaveServiceConfigTemplate resolves placeholders inside the same transaction
// as the service save, so a stale template cannot restore older secret values.
func (s *Store) SaveServiceConfigTemplate(ctx context.Context, svc *Service, env *string, previous *Service) error {
	return s.saveServiceConfig(ctx, svc, env, previous, true, nil)
}

func (s *Store) saveServiceConfig(ctx context.Context, svc *Service, env *string, previous *Service, template bool, prepare func(*sql.Tx, int64, string) (string, error)) error {
	normalizeDeploymentConfig(svc)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.preparePublishConfig(ctx, tx, svc, previous); err != nil {
		return err
	}
	var content string
	if env != nil {
		content = *env
		if template {
			current, err := s.getEnvFile(ctx, tx, svc.ID)
			if err != nil {
				return err
			}
			content, err = envfile.ResolveTemplate(current, content)
			if err != nil {
				return err
			}
		}
	}

	now := time.Now().UTC()
	id := svc.ID
	if id == 0 {
		res, err := tx.ExecContext(ctx, `INSERT INTO service (name,description,icon_url,watched_image,policy,cron_expr,deploy_script,health_url,is_self,deployment_mode,template_config,publish_enabled,publish_container_port,publish_port,publish_require_auth,config_version,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,0,?,?,?,?,?,?,1,?,?)`, svc.Name, svc.Description, svc.IconURL, svc.WatchedImage, svc.Policy, svc.CronExpr, svc.DeployScript, svc.HealthURL, svc.DeploymentMode, svc.TemplateConfig, boolToInt(svc.PublishEnabled), svc.PublishContainerPort, nullableInt(svc.PublishPort), boolToInt(svc.PublishRequireAuth), now.Unix(), now.Unix())
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		if err != nil {
			return err
		}
	} else {
		if previous == nil {
			return errors.New("previous service configuration is required for updates")
		}
		expected := *previous
		normalizeDeploymentConfig(&expected)
		res, err := tx.ExecContext(ctx, `UPDATE service SET description=?,icon_url=?,watched_image=?,policy=?,cron_expr=?,deploy_script=?,health_url=?,deployment_mode=?,template_config=?,publish_enabled=?,publish_container_port=?,publish_port=?,publish_require_auth=?,updated_at=?,config_version=config_version+1 WHERE id=? AND name=? AND is_self=0 AND config_version=? AND NOT EXISTS(SELECT 1 FROM backup_restore WHERE service_id=service.id)`, svc.Description, svc.IconURL, svc.WatchedImage, svc.Policy, svc.CronExpr, svc.DeployScript, svc.HealthURL, svc.DeploymentMode, svc.TemplateConfig, boolToInt(svc.PublishEnabled), svc.PublishContainerPort, nullableInt(svc.PublishPort), boolToInt(svc.PublishRequireAuth), now.Unix(), id, svc.Name, expected.ConfigVersion)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrServiceConflict
		}
	}
	group, err := setServiceGroup(ctx, tx, id, svc.Group)
	if err != nil {
		return err
	}
	if prepare != nil {
		content, err = prepare(tx, id, content)
		if err != nil {
			return err
		}
	}
	if env != nil {
		if err := s.writeEnvFile(ctx, tx, id, content); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if svc.ID == 0 {
		svc.CreatedAt = now
	}
	svc.ID, svc.UpdatedAt, svc.Group = id, now, group
	if previous == nil {
		svc.ConfigVersion = 1
	} else {
		svc.ConfigVersion = previous.ConfigVersion + 1
	}
	return nil
}

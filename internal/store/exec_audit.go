package store

import (
	"context"
	"encoding/json"
	"time"
)

// exec_audit is intentionally separate from deployment so command executions
// never affect rollback pauses, rollback target selection, LastDeploy, or
// resource deployment markers. service_id omits ON DELETE CASCADE (matching
// service_backup) so deleting a service cannot erase its audit trail.
const execAuditSchema = `
CREATE TABLE IF NOT EXISTS exec_audit (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	service_id INTEGER NOT NULL,
	service_name TEXT NOT NULL,
	tool TEXT NOT NULL CHECK(tool IN ('exec_container_command', 'run_one_shot')),
	client_id TEXT NOT NULL DEFAULT '',
	target TEXT NOT NULL,
	command TEXT NOT NULL,
	reason TEXT NOT NULL,
	exit_code INTEGER NOT NULL,
	timed_out INTEGER NOT NULL DEFAULT 0,
	truncated INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	started_at INTEGER NOT NULL,
	duration_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS exec_audit_service_started ON exec_audit(service_id, started_at DESC, id DESC);
`

type ExecAudit struct {
	ID          int64     `json:"id"`
	ServiceID   int64     `json:"service_id"`
	ServiceName string    `json:"service_name"`
	Tool        string    `json:"tool"`
	ClientID    string    `json:"client_id"`
	Target      string    `json:"target"`
	Command     []string  `json:"command"`
	Reason      string    `json:"reason"`
	ExitCode    int       `json:"exit_code"`
	TimedOut    bool      `json:"timed_out"`
	Truncated   bool      `json:"truncated"`
	Error       string    `json:"error,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	DurationMS  int64     `json:"duration_ms"`
}

func (s *Store) RecordExecAudit(ctx context.Context, entry *ExecAudit) error {
	if entry.StartedAt.IsZero() {
		entry.StartedAt = time.Now().UTC()
	}
	cmdJSON, err := json.Marshal(entry.Command)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO exec_audit (service_id, service_name, tool, client_id, target, command, reason, exit_code, timed_out, truncated, error, started_at, duration_ms)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		entry.ServiceID, entry.ServiceName, entry.Tool, entry.ClientID, entry.Target,
		string(cmdJSON), entry.Reason, entry.ExitCode, boolToInt(entry.TimedOut), boolToInt(entry.Truncated),
		entry.Error, entry.StartedAt.Unix(), entry.DurationMS,
	)
	if err != nil {
		return err
	}
	entry.ID, err = res.LastInsertId()
	return err
}

func (s *Store) ListExecAudits(ctx context.Context, serviceID int64, limit int) ([]ExecAudit, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	query := `SELECT id, service_id, service_name, tool, client_id, target, command, reason, exit_code, timed_out, truncated, error, started_at, duration_ms
		FROM exec_audit`
	var args []any
	if serviceID > 0 {
		query += ` WHERE service_id=?`
		args = append(args, serviceID)
	}
	query += ` ORDER BY started_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ExecAudit, 0)
	for rows.Next() {
		var item ExecAudit
		var cmdJSON string
		var timedOut, truncated int
		var started int64
		if err := rows.Scan(
			&item.ID, &item.ServiceID, &item.ServiceName, &item.Tool, &item.ClientID,
			&item.Target, &cmdJSON, &item.Reason, &item.ExitCode, &timedOut, &truncated,
			&item.Error, &started, &item.DurationMS,
		); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(cmdJSON), &item.Command); err != nil {
			return nil, err
		}
		item.TimedOut = timedOut != 0
		item.Truncated = truncated != 0
		item.StartedAt = time.Unix(started, 0).UTC()
		out = append(out, item)
	}
	return out, rows.Err()
}

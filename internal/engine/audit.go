package engine

import (
	"context"
	"database/sql"
)

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (e *CoreEngine) logAudit(
	ctx context.Context,
	execer sqlExecer,
	eventType, entityType, entityID, actor string,
	before, after any,
) error {
	var beforeArg, afterArg any
	if before != nil {
		beforeArg = marshalJSONString(before, "{}")
	}
	if after != nil {
		afterArg = marshalJSONString(after, "{}")
	}
	_, err := execer.ExecContext(ctx, `
		INSERT INTO audit_events (event_id, event_type, entity_type, entity_id, actor, before_json, after_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		e.newID("evt"),
		eventType,
		entityType,
		entityID,
		defaultActor(actor),
		beforeArg,
		afterArg,
		e.nowRFC3339(),
	)
	return err
}

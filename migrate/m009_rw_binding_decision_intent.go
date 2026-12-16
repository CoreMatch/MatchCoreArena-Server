package migrate

import (
	"context"
	"database/sql"
)

func applyV9(ctx context.Context, db *sql.DB) error {
	return ensureColumn(ctx, db, "rw_connection_attempts", "binding_decision_intent", "VARCHAR(16) NULL")
}

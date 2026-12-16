package migrate

import (
	"context"
	"database/sql"
)

func applyV8(ctx context.Context, db *sql.DB) error {
	return ensureTable(ctx, db, "rw_connection_attempts", `CREATE TABLE IF NOT EXISTS rw_connection_attempts (
		attempt_id BINARY(32) NOT NULL PRIMARY KEY,
		challenge_hash BINARY(32) NOT NULL,
		connection_id BINARY(32) NOT NULL,
		deployment VARBINARY(64) NOT NULL,
		lobby_id VARBINARY(64) NOT NULL,
		host VARBINARY(253) NOT NULL,
		port SMALLINT UNSIGNED NOT NULL,
		previous_attempt_id BINARY(32) NULL,
		core_uuid BINARY(16) NULL,
		launch_id BINARY(32) NULL,
		state VARCHAR(16) NOT NULL,
		game_uuid VARBINARY(255) NULL,
		game_name VARCHAR(64) NULL,
		binding_state VARCHAR(16) NULL,
		expires_at DATETIME(6) NOT NULL,
		binding_expires_at DATETIME(6) NULL,
		purge_at DATETIME(6) NOT NULL,
		UNIQUE KEY uq_rw_challenge_hash (challenge_hash),
		UNIQUE KEY uq_rw_deployment_connection (deployment, connection_id),
		INDEX idx_rw_purge_at (purge_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`)
}

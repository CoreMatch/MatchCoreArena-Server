package migrate

import (
	"context"
	"database/sql"
)

func applyV7(ctx context.Context, db *sql.DB) error {
	if err := ensureTable(ctx, db, "matchmaking_room_lifecycle", `CREATE TABLE IF NOT EXISTS matchmaking_room_lifecycle (
		group_id BIGINT NOT NULL PRIMARY KEY,
		join_deadline TIMESTAMP NOT NULL,
		state VARCHAR(16) NOT NULL DEFAULT 'waiting',
		ready BOOLEAN NOT NULL DEFAULT FALSE,
		revision BIGINT NOT NULL DEFAULT 0,
		last_event CHAR(36) NOT NULL DEFAULT '',
		reset_confirmed BOOLEAN NOT NULL DEFAULT FALSE,
		requires_template BOOLEAN NOT NULL DEFAULT FALSE,
		INDEX idx_waiting_deadline (state, ready, join_deadline)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`); err != nil {
		return err
	}
	if err := ensureTable(ctx, db, "matchmaking_room_presence", `CREATE TABLE IF NOT EXISTS matchmaking_room_presence (
		group_id BIGINT NOT NULL,
		user_uid BIGINT NOT NULL,
		status VARCHAR(16) NOT NULL,
		PRIMARY KEY (group_id, user_uid)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`); err != nil {
		return err
	}
	return ensureTable(ctx, db, "matchmaking_active_room_members", `CREATE TABLE IF NOT EXISTS matchmaking_active_room_members (
		user_uid BIGINT NOT NULL PRIMARY KEY,
		group_id BIGINT NOT NULL,
		INDEX idx_active_group (group_id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`)
}

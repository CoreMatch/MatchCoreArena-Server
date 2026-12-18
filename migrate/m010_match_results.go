package migrate

import (
	"context"
	"database/sql"
)

// Some pre-baseline installs recorded v1 without the team result fields.
// Preserve historical results and let team reports omit the legacy duel UIDs.
func applyV10(ctx context.Context, db *sql.DB) error {
	if err := ensureColumn(ctx, db, "matches", "winner_team_id", "VARCHAR(50) COMMENT '获胜队伍ID' AFTER loser_uid"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, db, "matches", "survival_rate", "DOUBLE DEFAULT 1.0 COMMENT '获胜队生存比例' AFTER winner_team_id"); err != nil {
		return err
	}
	for _, col := range []string{"winner_uid", "loser_uid"} {
		var missing int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'matches' AND COLUMN_NAME = ? AND COLUMN_DEFAULT IS NULL AND IS_NULLABLE = 'NO'", col).Scan(&missing); err != nil {
			return err
		}
		if missing != 0 {
			if _, err := db.ExecContext(ctx, "ALTER TABLE matches ALTER COLUMN "+col+" SET DEFAULT 0"); err != nil {
				return err
			}
		}
	}
	return nil
}

package migrate

import (
	"context"
	"database/sql"
)

// v11: bind the Minecraft profile selected in SamuelClient to the BedWars
// queue, accepted party consent and formed group. All columns are nullable
// so deployments without managed BedWars and pre-upgrade rows remain valid.
func applyV11(ctx context.Context, db *sql.DB) error {
	if err := ensureColumn(ctx, db, "matchmaking_queue", "profile_uuid",
		"CHAR(32) NULL COMMENT 'Bound Minecraft profile UUID for managed BedWars' AFTER party_id"); err != nil {
		return err
	}
	if err := ensureColumn(ctx, db, "matchmaking_party_invites", "profile_uuid",
		"CHAR(32) NULL COMMENT 'Invitee Minecraft profile bound at acceptance' AFTER consumed_at"); err != nil {
		return err
	}
	return ensureColumn(ctx, db, "matchmaking_group_members", "profile_uuid",
		"CHAR(32) NULL COMMENT 'Bound Minecraft profile UUID for this group seat' AFTER party_id")
}

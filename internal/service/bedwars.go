package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"MatchCoreArena-Server/internal/apperr"
)

const (
	roomWaiting   = "waiting"
	roomStarting  = "starting"
	roomRunning   = "running"
	roomCancelled = "cancelled"
	roomFinished  = "finished"
)

var roomEventIDPattern = regexp.MustCompile("^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$")

// ActiveRoomAssignment is the signed-in player's current launch destination.
type ActiveRoomAssignment struct {
	GroupID          int64      `json:"group_id"`
	MatchType        string     `json:"match_type"`
	ProfileUUID      string     `json:"profile_uuid,omitempty"`
	PublicJoinTarget JoinTarget `json:"public_join_target"`
	GameVersion      string     `json:"game_version"`
	ExpiresAt        time.Time  `json:"expires_at"`
}

type RoomLifecycle struct {
	GroupID          int64  `json:"group_id"`
	Room             string `json:"room"`
	State            string `json:"state"`
	Ready            bool   `json:"ready"`
	Revision         int64  `json:"revision"`
	RosterSize       int    `json:"roster_size"`
	ResetConfirmed   bool   `json:"reset_confirmed"`
	RequiresTemplate bool   `json:"requires_template"`
}

type RoomEvent struct {
	GroupID               int64    `json:"group_id" binding:"required,gt=0"`
	Room                  string   `json:"room" binding:"required,max=50"`
	EventID               string   `json:"event_id" binding:"required"`
	Revision              int64    `json:"revision" binding:"gte=0"`
	Action                string   `json:"action" binding:"required,oneof=presence start started reset recovery"`
	Present               []string `json:"present" binding:"max=128"`
	Reconnectable         []string `json:"reconnectable" binding:"max=128"`
	AttendanceInterrupted bool     `json:"attendance_interrupted,omitempty"`
}

type roomAssignmentRow struct {
	groupID                                        int64
	matchType, formedAt, server, room, team, state string
	profileUUID                                    string
	rosterSize                                     int
	deadline, dbTime                               int64
}

func (s *matchmakingService) activeBedWarsRoom(ctx context.Context, uid int64) (*roomAssignmentRow, error) {
	var row roomAssignmentRow
	err := s.db.QueryRowContext(ctx, `
		SELECT g.id, g.match_type, g.formed_at, b.server_name, b.room_name, gm.team_id,
			COALESCE(gm.profile_uuid, ''),
			l.state, UNIX_TIMESTAMP(l.join_deadline), UNIX_TIMESTAMP(),
			(SELECT COUNT(*) FROM matchmaking_group_members WHERE group_id = g.id)
		FROM matchmaking_active_room_members a
		JOIN matchmaking_groups g ON g.id = a.group_id
		JOIN matchmaking_group_members gm ON gm.group_id = g.id AND gm.user_uid = a.user_uid
		JOIN matchmaking_room_bindings b ON b.group_id = g.id
		JOIN matchmaking_room_lifecycle l ON l.group_id = g.id
		LEFT JOIN matchmaking_room_presence p ON p.group_id = g.id AND p.user_uid = a.user_uid
		WHERE a.user_uid = ? AND l.reset_confirmed = FALSE AND (
			(l.state IN ('waiting', 'starting') AND (l.join_deadline > NOW() OR l.ready))
			OR (l.state = 'running' AND p.status IN ('present', 'reconnectable'))
		)`, uid).Scan(&row.groupID, &row.matchType, &row.formedAt, &row.server, &row.room, &row.team,
		&row.profileUUID, &row.state, &row.deadline, &row.dbTime, &row.rosterSize)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &row, err
}

func (s *matchmakingService) desktopRoom(row *roomAssignmentRow) *ActiveRoomAssignment {
	if row == nil {
		return nil
	}
	bw := s.cfg.BedWars
	expires := row.dbTime + 60
	if row.deadline > row.dbTime && row.state != roomRunning && row.deadline < expires {
		expires = row.deadline
	}
	return &ActiveRoomAssignment{
		GroupID: row.groupID, MatchType: row.matchType, ProfileUUID: row.profileUUID,
		PublicJoinTarget: JoinTarget(bw.PublicJoinTarget), GameVersion: bw.GameVersion,
		ExpiresAt: time.Unix(expires, 0).UTC(),
	}
}

func (s *matchmakingService) RejoinRoom(ctx context.Context, uid, groupID int64) (*ActiveRoomAssignment, error) {
	if s.cfg.BedWars == nil || uid <= 0 {
		return nil, apperr.New(apperr.CodeMCAMatchNotFound, "no active BedWars assignment")
	}
	row, err := s.activeBedWarsRoom(ctx, uid)
	if err != nil {
		return nil, err
	}
	if row == nil || row.groupID != groupID {
		return nil, apperr.New(apperr.CodeMCAMatchNotFound, "the BedWars assignment is no longer available")
	}
	if _, err := s.revalidateBoundProfile(ctx, uid, row.profileUUID); err != nil {
		return nil, err
	}
	return s.desktopRoom(row), nil
}

func (s *matchmakingService) roomServer(server string) error {
	if s.cfg.BedWars != nil {
		if _, ok := s.cfg.FindServer(server); ok {
			return nil
		}
	}
	return apperr.New(apperr.CodeMCAMatchNotFound, "unconfigured BedWars server")
}

const roomLifecycleSelect = `
	SELECT l.group_id, b.room_name, l.state, l.ready, l.revision, l.reset_confirmed, l.requires_template,
		(SELECT COUNT(*) FROM matchmaking_group_members WHERE group_id = l.group_id)
	FROM matchmaking_room_bindings b
	JOIN matchmaking_room_lifecycle l ON l.group_id = b.group_id
	WHERE b.server_name = ?`

func (s *matchmakingService) Rooms(ctx context.Context, server string) ([]RoomLifecycle, error) {
	if err := s.roomServer(server); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, roomLifecycleSelect+" ORDER BY b.room_name", server)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	rooms := make([]RoomLifecycle, 0)
	for rows.Next() {
		var r RoomLifecycle
		if err := rows.Scan(&r.GroupID, &r.Room, &r.State, &r.Ready, &r.Revision, &r.ResetConfirmed, &r.RequiresTemplate, &r.RosterSize); err != nil {
			return nil, err
		}
		rooms = append(rooms, r)
	}
	return rooms, rows.Err()
}

func (s *matchmakingService) RoomEvent(ctx context.Context, server string, e RoomEvent) (*RoomLifecycle, error) {
	if err := s.roomServer(server); err != nil {
		return nil, err
	}
	if !roomEventIDPattern.MatchString(e.EventID) {
		return nil, apperr.New(apperr.CodeMCAInvalidRequest, "invalid event_id")
	}

	presence := make(map[int64]string, len(e.Present)+len(e.Reconnectable))
	if len(e.Present)+len(e.Reconnectable) > 0 {
		bindings, boundCount, err := s.groupProfileBindings(ctx, e.GroupID)
		if err != nil {
			return nil, err
		}
		for status, uuids := range map[string][]string{"present": e.Present, "reconnectable": e.Reconnectable} {
			for _, rawUUID := range uuids {
				compact, ok := normalizeCompactUUID(rawUUID)
				if !ok {
					return nil, apperr.New(apperr.CodeMCAInvalidRequest, "invalid player UUID")
				}
				uid, bound := bindings[compact]
				if !bound {
					if boundCount > 0 {
						return nil, apperr.New(apperr.CodeMCABedWarsProfileMismatch,
							"room participant does not match the Minecraft profile bound to this group")
					}
					uid, err = resolveUUID(ctx, s.authClient, s.redis, rawUUID)
					if err != nil {
						return nil, apperr.New(apperr.CodeMCAInvalidRequest, "unresolved room participant UUID")
					}
				}
				if _, exists := presence[uid]; exists {
					return nil, apperr.New(apperr.CodeMCAInvalidRequest, "duplicate room participant")
				}
				presence[uid] = status
			}
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var room RoomLifecycle
	var expired bool
	var lastEvent string
	err = tx.QueryRowContext(ctx, `
		SELECT l.group_id, b.room_name, l.state, l.ready, l.revision, l.reset_confirmed, l.requires_template,
			l.join_deadline <= NOW(), l.last_event
		FROM matchmaking_room_bindings b
		JOIN matchmaking_room_lifecycle l ON l.group_id = b.group_id
		WHERE b.server_name = ? AND b.room_name = ? AND l.group_id = ? FOR UPDATE`, server, e.Room, e.GroupID).
		Scan(&room.GroupID, &room.Room, &room.State, &room.Ready, &room.Revision, &room.ResetConfirmed, &room.RequiresTemplate, &expired, &lastEvent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, apperr.New(apperr.CodeMCAMatchNotFound, "no reservation for this room and group")
	}
	if err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM matchmaking_group_members WHERE group_id = ?", e.GroupID).Scan(&room.RosterSize); err != nil {
		return nil, err
	}
	if e.EventID == lastEvent || e.Revision != room.Revision {
		return &room, nil
	}

	oldState := room.State
	switch e.Action {
	case "presence", "start", "started":
		if room.State == roomCancelled || room.State == roomFinished || room.ResetConfirmed {
			return &room, nil
		}
		present, err := storeRoomPresence(ctx, tx, e.GroupID, presence)
		if err != nil {
			return nil, err
		}
		room.applyPresence(e.Action, present, expired, e.AttendanceInterrupted)
	case "recovery":
		if (room.State == roomRunning || room.State == roomStarting) && !room.ResetConfirmed {
			room.State = roomCancelled
			room.Ready = false
			room.RequiresTemplate = true
		} else if room.State == roomFinished && !room.ResetConfirmed {
			room.RequiresTemplate = true
		}
		if room.State == roomWaiting {
			if _, err := tx.ExecContext(ctx, "DELETE FROM matchmaking_room_presence WHERE group_id = ?", e.GroupID); err != nil {
				return nil, err
			}
			room.applyPresence("presence", 0, expired, true)
		}
	case "reset":
		if room.State == roomWaiting || room.State == roomStarting {
			return nil, apperr.New(apperr.CodeMCAInvalidRequest, "room reset requires a terminal game cycle")
		}
		room.ResetConfirmed = true
		room.RequiresTemplate = false
	default:
		return nil, apperr.New(apperr.CodeMCAInvalidRequest, "invalid room event")
	}

	room.Revision++
	_, err = tx.ExecContext(ctx, `
		UPDATE matchmaking_room_lifecycle
		SET state = ?, ready = ?, revision = ?, last_event = ?, reset_confirmed = ?, requires_template = ?
		WHERE group_id = ?`, room.State, room.Ready, room.Revision, e.EventID, room.ResetConfirmed, room.RequiresTemplate, room.GroupID)
	if err != nil {
		return nil, err
	}
	if room.State == roomCancelled && oldState != room.State {
		if _, err = tx.ExecContext(ctx, "DELETE FROM matchmaking_active_room_members WHERE group_id = ?", room.GroupID); err != nil {
			return nil, err
		}
	}
	if room.ResetConfirmed && (room.State == roomCancelled || room.State == roomFinished) {
		if _, err = tx.ExecContext(ctx, "DELETE FROM matchmaking_room_bindings WHERE group_id = ?", room.GroupID); err != nil {
			return nil, err
		}
	}
	return &room, tx.Commit()
}

func (r *RoomLifecycle) applyPresence(action string, present int, expired, interrupted bool) {
	if r.State == roomRunning {
		return
	}
	r.Ready = present == r.RosterSize && (!expired || r.Ready && !interrupted)
	switch {
	case !r.Ready && expired:
		r.State = roomCancelled
	case !r.Ready:
		r.State = roomWaiting
	case action == "start":
		r.State = roomStarting
	case action == "started" && r.State == roomStarting:
		r.State = roomRunning
	}
}

func storeRoomPresence(ctx context.Context, tx *sql.Tx, groupID int64, presence map[int64]string) (int, error) {
	if _, err := tx.ExecContext(ctx, "DELETE FROM matchmaking_room_presence WHERE group_id = ?", groupID); err != nil {
		return 0, err
	}
	present := 0
	for uid, status := range presence {
		result, err := tx.ExecContext(ctx, `
			INSERT INTO matchmaking_room_presence (group_id, user_uid, status)
			SELECT group_id, user_uid, ? FROM matchmaking_group_members WHERE group_id = ? AND user_uid = ?`, status, groupID, uid)
		if err != nil {
			return 0, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return 0, err
			}
			return 0, apperr.New(apperr.CodeMCAInvalidRequest, "room participant is outside the match roster")
		}
		if status == "present" {
			present++
		}
	}
	return present, nil
}

// groupProfileBindings returns the compact Minecraft profile bound to each
// seat of the group. An empty map with boundCount=0 denotes a legacy group
// created before profile binding existed.
func (s *matchmakingService) groupProfileBindings(ctx context.Context, groupID int64) (map[string]int64, int, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT user_uid, COALESCE(profile_uuid, '') FROM matchmaking_group_members WHERE group_id = ?", groupID)
	if err != nil {
		return nil, 0, fmt.Errorf("query group profile bindings: %w", err)
	}
	defer rows.Close()
	bindings := make(map[string]int64)
	for rows.Next() {
		var uid int64
		var raw string
		if err := rows.Scan(&uid, &raw); err != nil {
			return nil, 0, fmt.Errorf("scan group profile binding: %w", err)
		}
		if raw == "" {
			continue
		}
		compact, ok := normalizeCompactUUID(raw)
		if !ok {
			return nil, 0, fmt.Errorf("invalid stored profile UUID for uid %d", uid)
		}
		bindings[compact] = uid
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate group profile bindings: %w", err)
	}
	return bindings, len(bindings), nil
}

func (e *MatchmakingEngine) expireBedWarsRooms(ctx context.Context) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		UPDATE matchmaking_room_lifecycle
		SET state = 'cancelled', revision = revision + 1
		WHERE state IN ('waiting', 'starting') AND ready = FALSE AND join_deadline <= NOW()`); err != nil {
		return fmt.Errorf("cancel expired BedWars rooms: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE a FROM matchmaking_active_room_members a
		JOIN matchmaking_room_lifecycle l ON l.group_id = a.group_id
		WHERE l.state = 'cancelled'`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *matchmakingService) rejectActiveRoom(ctx context.Context, uid int64) error {
	if s.cfg.BedWars == nil {
		return nil
	}
	var groupID int64
	err := s.db.QueryRowContext(ctx, "SELECT group_id FROM matchmaking_active_room_members WHERE user_uid = ?", uid).Scan(&groupID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return apperr.New(apperr.CodeMCAQueueAlreadyJoined, "player already has an active BedWars match")
}

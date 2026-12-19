package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	goredis "github.com/redis/go-redis/v9"

	"MatchCoreArena-Server/config"
	"MatchCoreArena-Server/internal/apperr"
	"MatchCoreArena-Server/internal/auth"
	"MatchCoreArena-Server/internal/metrics"
)

// QueueEntry 匹配队列条目。
type QueueEntry struct {
	UID         int64  `json:"uid"`
	MatchType   string `json:"match_type"`
	RankScore   int    `json:"rank_score"`
	PartyID     int64  `json:"party_id,omitempty"`
	EnqueuedAt  string `json:"enqueued_at"`
	ProfileUUID string `json:"profile_uuid,omitempty"`
}

// GroupMember 成局成员。
type GroupMember struct {
	UID       int64  `json:"uid"`
	TeamID    string `json:"team_id"`
	RankScore int    `json:"rank_score"`
	PartyID   int64  `json:"party_id,omitempty"`
}

// JoinTarget 成局下发的游戏服务器地址（交接链路用）。
// 字段名与 MCA 客户端 interop 载荷的 join_target 对齐；服务端未配置
// 时整个字段省略（omitempty），客户端回落本地配置。
type JoinTarget struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// FormedGroup 匹配成局记录。
type FormedGroup struct {
	GroupID   int64         `json:"group_id"`
	MatchType string        `json:"match_type"`
	FormedAt  string        `json:"formed_at"`
	Members   []GroupMember `json:"members"`
	// Room 成局预占的房间标识（契约 1.10.0 房间层）：属于目标子服的
	// 命名空间；未启用房间层或预占已失效时省略。
	Room       string      `json:"room,omitempty"`
	JoinTarget *JoinTarget `json:"join_target,omitempty"`
}

// QueueStats 队列规模统计（只读展示用，不参与入队/成局逻辑）。
type QueueStats struct {
	Players            int64 `json:"players"`              // 当前排队玩家数
	Parties            int64 `json:"parties"`              // 队伍数（按 party 计，单人不计）
	AverageWaitSeconds int64 `json:"average_wait_seconds"` // 平均等待时长（秒）
}

// MatchmakingStatus 用户当前匹配状态。
type MatchmakingStatus struct {
	InQueue          bool                  `json:"in_queue"`
	QueueEntry       *QueueEntry           `json:"queue_entry,omitempty"`
	RecentGroups     []FormedGroup         `json:"recent_groups"`
	QueueStats       QueueStats            `json:"queue_stats"`
	ActiveAssignment *ActiveRoomAssignment `json:"active_assignment,omitempty"`
	BedWarsRooms     bool                  `json:"bedwars_rooms,omitempty"`
	BedWarsGroupID   int64                 `json:"bedwars_group_id,omitempty"`
}

// MatchAssignment 玩家当前的成局分配（代理路由用，契约
// matchcorearena-business.yaml 1.9.0/1.10.0）。Assigned 为 false 时其余
// 字段全部省略（Reason 除外）；房间层下 Assigned 为 true 时 JoinTarget
// （绑定的子服地址）与 Room 必然同时出现。JoinTarget 在无房间层的旧
// 部署沿用成局记录的下发规则（未配置则省略）。
// 只含路由所需的最小信息：无成员名单、无评分、无载荷。
type MatchAssignment struct {
	Assigned bool `json:"assigned"`
	// Reason 仅在 Assigned 为 false 但存在有效成局时给出原因
	//（目前只有 no_room_available）；普通"无分配"省略。
	Reason    string `json:"reason,omitempty"`
	GroupID   int64  `json:"group_id,omitempty"`
	MatchType string `json:"match_type,omitempty"`
	FormedAt  string `json:"formed_at,omitempty"`
	TeamID    string `json:"team_id,omitempty"`
	// Room 预占的房间标识：属于目标子服的命名空间（子服侧自己的
	// arena/游戏名），按静态清单解析。
	Room        string      `json:"room,omitempty"`
	JoinTarget  *JoinTarget `json:"join_target,omitempty"`
	Server      string      `json:"server,omitempty"`
	RoomState   string      `json:"room_state,omitempty"`
	RosterSize  int         `json:"roster_size,omitempty"`
	ProfileUUID string      `json:"profile_uuid,omitempty"`
}

// AssignmentReasonNoRoom 有效成局但无法提供房间（预占过期/清单变更）。
const AssignmentReasonNoRoom = "no_room_available"

// 组队邀请状态（契约 1.11.0 同意机制）。expired 不落库：pending 行超过
// expires_at 后由读取方惰性判定（无后台清扫）。
const (
	InviteStatusPending  = "pending"
	InviteStatusAccepted = "accepted"
	InviteStatusRejected = "rejected"
	InviteStatusExpired  = "expired"
)

// PartyInvite 组队邀请（组队入队的同意凭证）。字段形态与契约
// matchcorearena-business.yaml 1.11.0 的 PartyInvite schema 对齐。
type PartyInvite struct {
	ID          int64  `json:"id"`
	InviterUID  int64  `json:"inviter_uid"`
	InviteeUID  int64  `json:"invitee_uid"`
	MatchType   string `json:"match_type"`
	Status      string `json:"status"` // pending/accepted/rejected/expired（过期为读取时的有效态）
	CreatedAt   string `json:"created_at"`
	ExpiresAt   string `json:"expires_at"`
	ResolvedAt  string `json:"resolved_at,omitempty"`  // 接受/拒绝时间
	ConsumedAt  string `json:"consumed_at,omitempty"`  // 被组队入队消费的时间
	ProfileUUID string `json:"profile_uuid,omitempty"` // accepted 时绑定的 Minecraft profile
}

// MatchmakingService 匹配业务接口。
type MatchmakingService interface {
	// Join 加入匹配队列。partyMembers 为成员 UUID 列表（与运维台字段
	// 同名同义）：非空时解析为 uid、建立临时队伍并整队入队；为空时
	// 单人入队（调用者不得已在队伍中）。profileUUID 为 SamuelClient
	// 当前选中的 Minecraft profile；托管 BedWars 下必填并绑定到队列。
	Join(ctx context.Context, uid int64, matchType string, partyMembers []string, profileUUID string) ([]*QueueEntry, error)
	// Leave 离开匹配队列；以队伍入队时整队移出并清理临时队伍。
	Leave(ctx context.Context, uid int64) error
	// Status 查询用户排队状态与本人相关的近期成局记录。
	Status(ctx context.Context, uid int64) (*MatchmakingStatus, error)
	// Assignment 按玩家 UUID 查询当前有效成局分配（代理路由用，仅
	// OPS 端点调用）：最近一次成局在"未被结算消费且未过
	// assignment_ttl_seconds"时视为有效。
	Assignment(ctx context.Context, uuid string) (*MatchAssignment, error)
	// AssignmentForProfile 按 Minecraft profile UUID 查询 BedWars 分配：
	// 经 Yggdrasil 解析归属后要求群组席位绑定的 profile 与其一致。
	AssignmentForProfile(ctx context.Context, profileUUID string) (*MatchAssignment, error)
	// QueueDepth 按模式统计队列深度（可观测性用）。
	QueueDepth(ctx context.Context) (map[string]int64, error)
	// Invite 向成员 UUID 列表发出组队邀请（契约 1.11.0 同意机制）：
	// 只建 pending 邀请，不入队；名单不得含调用者本人。
	Invite(ctx context.Context, callerUID int64, matchType string, memberUUIDs []string) ([]*PartyInvite, error)
	// MyInvites 列出本人相关（发出或收到）的邀请，新到旧，至多 50 条；
	// 过期的 pending 邀请以 expired 有效态返回。
	MyInvites(ctx context.Context, uid int64) ([]*PartyInvite, error)
	// AcceptInvite 被邀请人接受邀请（终态）；仅受邀人可操作，过期/
	// 已终态的邀请分别以类型化错误拒绝。托管 BedWars 下同时绑定
	// profileUUID。
	AcceptInvite(ctx context.Context, uid int64, inviteID int64, profileUUID string) (*PartyInvite, error)
	// RejectInvite 被邀请人拒绝邀请（终态）；错误面与 AcceptInvite 相同。
	RejectInvite(ctx context.Context, uid int64, inviteID int64) (*PartyInvite, error)
}

type matchmakingService struct {
	db         *sql.DB
	cfg        config.MatchmakingConfig
	authClient *auth.Client
	redis      *goredis.Client
}

// NewMatchmakingService 创建 MatchmakingService 实例。
// authClient/redis 用于组队入队时的 UUID→uid 解析（与对局上报同一
// 信任边界：uid 只来自 HRPAuth 解析结果）。
func NewMatchmakingService(db *sql.DB, cfg config.MatchmakingConfig, authClient *auth.Client, redis *goredis.Client) *matchmakingService {
	return &matchmakingService{db: db, cfg: cfg, authClient: authClient, redis: redis}
}

// maxTeamSize 返回模式的最大队伍人数。
func maxTeamSize(mode config.MatchMode) int {
	maxSize := 0
	for _, n := range mode.TeamSizes {
		if n > maxSize {
			maxSize = n
		}
	}
	return maxSize
}

// Join 加入匹配队列。
//
// 单人入队：不在任何队伍中才可单独排队。
// 队伍入队（partyMembers 非空）：成员 UUID 解析为 uid 后建立临时队伍，
// 全队作为一个单位写入队列；人数须在 [2, 模式单队上限] 内。
// 返回本次入队的全部队列条目（队伍入队时为多条）。
func (s *matchmakingService) Join(ctx context.Context, uid int64, matchType string, partyMembers []string, profileUUID string) ([]*QueueEntry, error) {
	if !s.cfg.Enabled {
		return nil, apperr.New(apperr.CodeMCAInvalidRequest, "匹配系统未启用")
	}
	mode, ok := s.cfg.FindMode(matchType)
	if !ok {
		return nil, apperr.New(apperr.CodeMCAInvalidRequest,
			fmt.Sprintf("未知匹配模式: %s", matchType))
	}

	if len(partyMembers) > 0 {
		return s.joinAsParty(ctx, uid, mode, partyMembers, profileUUID)
	}
	boundProfile, err := s.requireProfileBinding(ctx, uid, profileUUID)
	if err != nil {
		return nil, err
	}
	if err := s.rejectActiveRoom(ctx, uid); err != nil {
		return nil, err
	}

	if in, _, err := s.partyOf(ctx, uid); err != nil {
		return nil, err
	} else if in {
		return nil, apperr.New(apperr.CodeMCAPartyAlreadyInParty, "已在队伍中，请以队伍为单位排队")
	}

	score, err := s.getUserRankScore(ctx, uid)
	if err != nil {
		return nil, err
	}
	entry, err := s.insertQueueEntry(ctx, uid, mode.MatchType, score, nil, boundProfile)
	if err != nil {
		return nil, err
	}
	metrics.Default.Inc(metrics.MatchmakingJoinTotal, 1)
	return []*QueueEntry{entry}, nil
}

// joinAsParty 以队伍为单位整体入队（事务）：解析成员 UUID、校验同意
// （契约 1.11.0）、建立临时队伍、全队写入队列、消费用掉的邀请同意。
// 临时队伍在成局或整队离队时清理。
func (s *matchmakingService) joinAsParty(ctx context.Context, callerUID int64, mode config.MatchMode, members []string, callerProfileRaw string) ([]*QueueEntry, error) {
	if len(members) < 2 {
		return nil, apperr.New(apperr.CodeMCAInvalidRequest, "party_members 至少需要 2 名成员")
	}
	if len(members) > maxTeamSize(mode) {
		return nil, apperr.New(apperr.CodeMCAPartyFull,
			fmt.Sprintf("队伍人数超出模式 %s 单队上限 %d 人", mode.MatchType, maxTeamSize(mode)))
	}
	seenUUID := make(map[string]bool, len(members))
	for _, uuid := range members {
		if uuid == "" {
			return nil, apperr.New(apperr.CodeMCAInvalidRequest, "party_members 含空 UUID")
		}
		if seenUUID[uuid] {
			return nil, apperr.New(apperr.CodeMCAInvalidRequest,
				fmt.Sprintf("party_members 含重复成员: %s", uuid))
		}
		seenUUID[uuid] = true
	}

	uids := make([]int64, 0, len(members))
	for _, uuid := range members {
		memberUID, err := resolveUUID(ctx, s.authClient, s.redis, uuid)
		if err != nil {
			switch {
			case errors.Is(err, auth.ErrUserNotFound):
				return nil, apperr.New(apperr.CodeMCAUserNotFound,
					fmt.Sprintf("队伍成员 (uuid: %s) 在 Armorial 中不存在", uuid))
			case errors.Is(err, auth.ErrServiceAuth):
				return nil, apperr.New(apperr.CodeOAuthHRPAuthDown,
					"Armorial 服务凭据不可用，无法解析队伍成员身份")
			default:
				return nil, apperr.New(apperr.CodeOAuthHRPAuthDown,
					fmt.Sprintf("解析队伍成员 (uuid: %s) 身份失败", uuid))
			}
		}
		if err := s.rejectActiveRoom(ctx, memberUID); err != nil {
			return nil, err
		}
		uids = append(uids, memberUID)
	}

	// 同意机制（契约 1.11.0，默认拒绝）：
	// 1) 调用者必须在名单内——否则任何人都能把他人拉进队列动其评分；
	// 2) 其余成员必须已接受调用者对本模式的邀请（accepted、未过期、
	//    未消费）；入队事务内消费这些同意。
	callerInRoster := false
	for _, memberUID := range uids {
		if memberUID == callerUID {
			callerInRoster = true
			break
		}
	}
	if !callerInRoster {
		return nil, apperr.New(apperr.CodeMCACallerNotInRoster,
			"party_members 必须包含调用者本人的 UUID")
	}
	callerProfile, err := s.requireProfileBinding(ctx, callerUID, callerProfileRaw)
	if err != nil {
		return nil, err
	}
	boundProfiles := make(map[int64]string, len(uids))
	boundProfiles[callerUID] = callerProfile

	consumeIDs := make([]int64, 0, len(uids)-1)
	for _, memberUID := range uids {
		if memberUID == callerUID {
			continue
		}
		var inviteID int64
		var storedProfile sql.NullString
		err := s.db.QueryRowContext(ctx,
			`SELECT id, profile_uuid FROM matchmaking_party_invites
			 WHERE inviter_uid = ? AND invitee_uid = ? AND match_type = ?
			   AND status = ? AND consumed_at IS NULL AND expires_at > NOW()
			 ORDER BY resolved_at DESC LIMIT 1`,
			callerUID, memberUID, mode.MatchType, InviteStatusAccepted,
		).Scan(&inviteID, &storedProfile)
		if err == sql.ErrNoRows {
			return nil, apperr.New(apperr.CodeMCAConsentMissing,
				fmt.Sprintf("成员 (uid: %d) 未接受组队邀请——须先经 /api/matchmaking/invites 邀请并由本人接受", memberUID))
		}
		if err != nil {
			return nil, fmt.Errorf("查询组队同意失败 (uid: %d): %w", memberUID, err)
		}
		if s.cfg.BedWars != nil {
			if !storedProfile.Valid || storedProfile.String == "" {
				return nil, apperr.New(apperr.CodeMCAConsentMissing,
					fmt.Sprintf("成员 (uid: %d) 的邀请尚未绑定 Minecraft 角色，请重新邀请并由本人接受", memberUID))
			}
			bound, err := s.requireProfileBinding(ctx, memberUID, storedProfile.String)
			if err != nil {
				return nil, err
			}
			boundProfiles[memberUID] = bound
		}
		consumeIDs = append(consumeIDs, inviteID)
	}

	// 成员不得已在其他队伍中（队伍入队期间必然在队）。
	for _, memberUID := range uids {
		if in, _, err := s.partyOf(ctx, memberUID); err != nil {
			return nil, err
		} else if in {
			return nil, apperr.New(apperr.CodeMCAPartyAlreadyInParty,
				fmt.Sprintf("成员 (uid: %d) 已在其他队伍中", memberUID))
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开启事务失败: %w", err)
	}
	defer tx.Rollback()

	// 临时队伍：leader_uid 记录名单首位（成局/离队时按 party_id 清理）。
	res, err := tx.ExecContext(ctx,
		"INSERT INTO matchmaking_parties (leader_uid, match_type) VALUES (?, ?)",
		uids[0], mode.MatchType,
	)
	if err != nil {
		return nil, fmt.Errorf("创建队伍失败: %w", err)
	}
	partyID, _ := res.LastInsertId()

	entries := make([]*QueueEntry, 0, len(uids))
	for _, memberUID := range uids {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO matchmaking_party_members (party_id, user_uid) VALUES (?, ?)",
			partyID, memberUID,
		); err != nil {
			var me *gomysql.MySQLError
			if errors.As(err, &me) && me.Number == 1062 {
				return nil, apperr.New(apperr.CodeMCAPartyAlreadyInParty, "队伍中有成员已在其他队伍中")
			}
			return nil, fmt.Errorf("写入队伍成员失败: %w", err)
		}
		score, err := s.getUserRankScore(ctx, memberUID)
		if err != nil {
			return nil, err
		}
		var profileArg any
		if boundProfiles[memberUID] != "" {
			profileArg = boundProfiles[memberUID]
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO matchmaking_queue (user_uid, match_type, rank_score, party_id, profile_uuid) VALUES (?, ?, ?, ?, ?)",
			memberUID, mode.MatchType, score, partyID, profileArg,
		); err != nil {
			var me *gomysql.MySQLError
			if errors.As(err, &me) && me.Number == 1062 {
				return nil, apperr.New(apperr.CodeMCAQueueAlreadyJoined, "队伍中有成员已在匹配队列中")
			}
			return nil, fmt.Errorf("加入匹配队列失败: %w", err)
		}
		entries = append(entries, &QueueEntry{UID: memberUID, MatchType: mode.MatchType, RankScore: score, PartyID: partyID, ProfileUUID: boundProfiles[memberUID]})
	}

	// 消费本次入队用到的邀请同意（同事务：入队失败则不消费）。
	for _, inviteID := range consumeIDs {
		if _, err := tx.ExecContext(ctx,
			"UPDATE matchmaking_party_invites SET consumed_at = NOW() WHERE id = ? AND consumed_at IS NULL",
			inviteID,
		); err != nil {
			return nil, fmt.Errorf("消费组队同意失败 (invite: %d): %w", inviteID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交事务失败: %w", err)
	}
	metrics.Default.Inc(metrics.PartiesCreatedTotal, 1)
	metrics.Default.Inc(metrics.MatchmakingJoinTotal, int64(len(entries)))
	return entries, nil
}

// inviteColumns 邀请查询的统一列序（scan 与之一致）。
const inviteColumns = `id, inviter_uid, invitee_uid, match_type, status,
	created_at, expires_at, resolved_at, consumed_at, profile_uuid`

// scanInvite 扫描一行邀请；过期惰性判定——pending 且已过 expires_at
// 的以 expired 有效态返回（不落库、无后台清扫）。
func scanInvite(scanner interface {
	Scan(dest ...any) error
}, now time.Time) (*PartyInvite, error) {
	var inv PartyInvite
	var resolvedAt, consumedAt, profileUUID sql.NullString
	if err := scanner.Scan(&inv.ID, &inv.InviterUID, &inv.InviteeUID, &inv.MatchType,
		&inv.Status, &inv.CreatedAt, &inv.ExpiresAt, &resolvedAt, &consumedAt, &profileUUID); err != nil {
		return nil, err
	}
	inv.ResolvedAt = resolvedAt.String
	inv.ConsumedAt = consumedAt.String
	inv.ProfileUUID = profileUUID.String
	if inv.Status == InviteStatusPending {
		if expiresAt, perr := parseDBTime(inv.ExpiresAt); perr == nil && !expiresAt.After(now) {
			inv.Status = InviteStatusExpired
		}
	}
	return &inv, nil
}

// parseDBTime 解析 MySQL TIMESTAMP 扫描出的字符串（parseTime 驱动的
// 常见格式），用于过期判定。
func parseDBTime(s string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析时间: %q", s)
}

// Invite 发出组队邀请（只建 pending 邀请，不入队）。
func (s *matchmakingService) Invite(ctx context.Context, callerUID int64, matchType string, memberUUIDs []string) ([]*PartyInvite, error) {
	if !s.cfg.Enabled {
		return nil, apperr.New(apperr.CodeMCAInvalidRequest, "匹配系统未启用")
	}
	mode, ok := s.cfg.FindMode(matchType)
	if !ok {
		return nil, apperr.New(apperr.CodeMCAInvalidRequest,
			fmt.Sprintf("未知匹配模式: %s", matchType))
	}
	if len(memberUUIDs) == 0 {
		return nil, apperr.New(apperr.CodeMCAInvalidRequest, "member_uuids 至少需要 1 名成员")
	}
	seenUUID := make(map[string]bool, len(memberUUIDs))
	for _, uuid := range memberUUIDs {
		if uuid == "" {
			return nil, apperr.New(apperr.CodeMCAInvalidRequest, "member_uuids 含空 UUID")
		}
		if seenUUID[uuid] {
			return nil, apperr.New(apperr.CodeMCAInvalidRequest,
				fmt.Sprintf("member_uuids 含重复成员: %s", uuid))
		}
		seenUUID[uuid] = true
	}

	// 解析成员身份（与对局上报同一信任边界），并拒绝邀请自己。
	uids := make([]int64, 0, len(memberUUIDs))
	for _, uuid := range memberUUIDs {
		memberUID, err := resolveUUID(ctx, s.authClient, s.redis, uuid)
		if err != nil {
			switch {
			case errors.Is(err, auth.ErrUserNotFound):
				return nil, apperr.New(apperr.CodeMCAUserNotFound,
					fmt.Sprintf("受邀成员 (uuid: %s) 在 Armorial 中不存在", uuid))
			case errors.Is(err, auth.ErrServiceAuth):
				return nil, apperr.New(apperr.CodeOAuthHRPAuthDown,
					"Armorial 服务凭据不可用，无法解析受邀成员身份")
			default:
				return nil, apperr.New(apperr.CodeOAuthHRPAuthDown,
					fmt.Sprintf("解析受邀成员 (uuid: %s) 身份失败", uuid))
			}
		}
		if memberUID == callerUID {
			return nil, apperr.New(apperr.CodeMCAInvalidRequest,
				"member_uuids 不得包含调用者本人的 UUID")
		}
		uids = append(uids, memberUID)
	}

	ttl := s.cfg.PartyInviteTTLSeconds
	invites := make([]*PartyInvite, 0, len(uids))
	for _, memberUID := range uids {
		// 已有未过期的 pending 邀请 → 冲突，不重复发。
		var existingID int64
		err := s.db.QueryRowContext(ctx,
			`SELECT id FROM matchmaking_party_invites
			 WHERE inviter_uid = ? AND invitee_uid = ? AND match_type = ?
			   AND status = ? AND expires_at > NOW() LIMIT 1`,
			callerUID, memberUID, mode.MatchType, InviteStatusPending,
		).Scan(&existingID)
		if err == nil {
			return nil, apperr.New(apperr.CodeMCAInviteExists,
				fmt.Sprintf("对成员 (uid: %d) 已有模式 %s 的待处理邀请 (id: %d)", memberUID, mode.MatchType, existingID))
		}
		if err != sql.ErrNoRows {
			return nil, fmt.Errorf("查询既有邀请失败 (uid: %d): %w", memberUID, err)
		}

		res, err := s.db.ExecContext(ctx,
			`INSERT INTO matchmaking_party_invites (inviter_uid, invitee_uid, match_type, status, expires_at)
			 VALUES (?, ?, ?, ?, DATE_ADD(NOW(), INTERVAL ? SECOND))`,
			callerUID, memberUID, mode.MatchType, InviteStatusPending, ttl,
		)
		if err != nil {
			return nil, fmt.Errorf("写入组队邀请失败 (uid: %d): %w", memberUID, err)
		}
		inviteID, _ := res.LastInsertId()
		inv, err := scanInvite(s.db.QueryRowContext(ctx,
			"SELECT "+inviteColumns+" FROM matchmaking_party_invites WHERE id = ?", inviteID,
		), time.Now())
		if err != nil {
			if err == sql.ErrNoRows {
				return nil, fmt.Errorf("回读组队邀请失败 (id: %d)", inviteID)
			}
			return nil, fmt.Errorf("回读组队邀请失败 (id: %d): %w", inviteID, err)
		}
		invites = append(invites, inv)
	}
	return invites, nil
}

// MyInvites 列出本人相关的邀请（新到旧，至多 50 条）。
func (s *matchmakingService) MyInvites(ctx context.Context, uid int64) ([]*PartyInvite, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+inviteColumns+` FROM matchmaking_party_invites
		 WHERE inviter_uid = ? OR invitee_uid = ?
		 ORDER BY id DESC LIMIT 50`, uid, uid)
	if err != nil {
		return nil, fmt.Errorf("查询组队邀请失败: %w", err)
	}
	defer rows.Close()
	now := time.Now()
	invites := make([]*PartyInvite, 0, 8)
	for rows.Next() {
		inv, err := scanInvite(rows, now)
		if err != nil {
			return nil, fmt.Errorf("读取组队邀请失败: %w", err)
		}
		invites = append(invites, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取组队邀请失败: %w", err)
	}
	return invites, nil
}

// AcceptInvite 接受邀请（终态），托管 BedWars 下同时绑定 Minecraft profile。
func (s *matchmakingService) AcceptInvite(ctx context.Context, uid int64, inviteID int64, profileUUID string) (*PartyInvite, error) {
	return s.resolveInviteTransition(ctx, uid, inviteID, InviteStatusAccepted, profileUUID)
}

// RejectInvite 拒绝邀请（终态）。
func (s *matchmakingService) RejectInvite(ctx context.Context, uid int64, inviteID int64) (*PartyInvite, error) {
	return s.resolveInviteTransition(ctx, uid, inviteID, InviteStatusRejected, "")
}

// resolveInviteTransition 执行邀请的接受/拒绝状态迁移：
// 不存在 → 404；非受邀人 → 403；已终态 → 409 resolved；已过期 → 409 expired。
func (s *matchmakingService) resolveInviteTransition(ctx context.Context, uid int64, inviteID int64, target, profileUUID string) (*PartyInvite, error) {
	var inviteeUID int64
	var status, expiresAt string
	err := s.db.QueryRowContext(ctx,
		"SELECT inviter_uid, invitee_uid, match_type, status, expires_at FROM matchmaking_party_invites WHERE id = ?",
		inviteID,
	).Scan(new(int64), &inviteeUID, new(string), &status, &expiresAt)
	if err == sql.ErrNoRows {
		return nil, apperr.New(apperr.CodeMCAInviteNotFound,
			fmt.Sprintf("组队邀请 (id: %d) 不存在", inviteID))
	}
	if err != nil {
		return nil, fmt.Errorf("查询组队邀请失败 (id: %d): %w", inviteID, err)
	}
	if inviteeUID != uid {
		return nil, apperr.New(apperr.CodeMCANotInvitee,
			"只有受邀人本人可以接受/拒绝该邀请")
	}
	if status != InviteStatusPending {
		return nil, apperr.New(apperr.CodeMCAInviteResolved,
			fmt.Sprintf("邀请 (id: %d) 已处于终态 %s", inviteID, status))
	}
	if exp, perr := parseDBTime(expiresAt); perr == nil && !exp.After(time.Now()) {
		return nil, apperr.New(apperr.CodeMCAInviteExpired,
			fmt.Sprintf("邀请 (id: %d) 已过期，请邀请人重新发起", inviteID))
	}
	var boundProfile any
	if target == InviteStatusAccepted {
		profile, err := s.requireProfileBinding(ctx, uid, profileUUID)
		if err != nil {
			return nil, err
		}
		if profile != "" {
			boundProfile = profile
		}
	}
	if _, err := s.db.ExecContext(ctx,
		"UPDATE matchmaking_party_invites SET status = ?, resolved_at = NOW(), profile_uuid = ? WHERE id = ?",
		target, boundProfile, inviteID,
	); err != nil {
		return nil, fmt.Errorf("更新组队邀请失败 (id: %d): %w", inviteID, err)
	}
	return scanInvite(s.db.QueryRowContext(ctx,
		"SELECT "+inviteColumns+" FROM matchmaking_party_invites WHERE id = ?", inviteID,
	), time.Now())
}

// insertQueueEntry 写入单条队列记录并回读 enqueued_at。
func (s *matchmakingService) insertQueueEntry(ctx context.Context, uid int64, matchType string, score int, partyID *int64, profileUUID string) (*QueueEntry, error) {
	var partyArg any
	if partyID != nil {
		partyArg = *partyID
	}
	var profileArg any
	if profileUUID != "" {
		profileArg = profileUUID
	}
	if _, err := s.db.ExecContext(ctx,
		"INSERT INTO matchmaking_queue (user_uid, match_type, rank_score, party_id, profile_uuid) VALUES (?, ?, ?, ?, ?)",
		uid, matchType, score, partyArg, profileArg,
	); err != nil {
		var me *gomysql.MySQLError
		if errors.As(err, &me) && me.Number == 1062 {
			return nil, apperr.New(apperr.CodeMCAQueueAlreadyJoined, "已在匹配队列中")
		}
		return nil, fmt.Errorf("加入匹配队列失败: %w", err)
	}
	entry := &QueueEntry{UID: uid, MatchType: matchType, RankScore: score, ProfileUUID: profileUUID}
	if partyID != nil {
		entry.PartyID = *partyID
	}
	var enqueuedAt string
	if err := s.db.QueryRowContext(ctx,
		"SELECT enqueued_at FROM matchmaking_queue WHERE user_uid = ?", uid,
	).Scan(&enqueuedAt); err != nil {
		return nil, fmt.Errorf("回读排队记录失败: %w", err)
	}
	entry.EnqueuedAt = enqueuedAt
	return entry, nil
}

// getUserRankScore 读取用户评分；缺行时懒建行（与结算路径同一模式与
// 信任边界），建行不可能时返回类型化错误。
func (s *matchmakingService) getUserRankScore(ctx context.Context, uid int64) (int, error) {
	var score int
	err := s.db.QueryRowContext(ctx,
		"SELECT rank_score FROM users WHERE uid = ? AND deleted_at IS NULL", uid,
	).Scan(&score)
	if err == nil {
		return score, nil
	}
	if err != sql.ErrNoRows {
		return 0, fmt.Errorf("查询用户评分失败: %w", err)
	}

	if _, err := s.db.ExecContext(ctx, "INSERT IGNORE INTO users (uid) VALUES (?)", uid); err != nil {
		return 0, fmt.Errorf("懒建行失败 (uid: %d): %w", uid, err)
	}
	err = s.db.QueryRowContext(ctx,
		"SELECT rank_score FROM users WHERE uid = ? AND deleted_at IS NULL", uid,
	).Scan(&score)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, apperr.New(apperr.CodeMCAUserNotProvisioned,
				fmt.Sprintf("用户 (uid: %d) users 行无法建立（uid 可能被已删除账户占用）", uid))
		}
		return 0, fmt.Errorf("查询用户评分失败: %w", err)
	}
	return score, nil
}

// partyOf 返回用户当前所在队伍（若有）。
func (s *matchmakingService) partyOf(ctx context.Context, uid int64) (bool, int64, error) {
	var partyID int64
	err := s.db.QueryRowContext(ctx,
		"SELECT party_id FROM matchmaking_party_members WHERE user_uid = ?", uid,
	).Scan(&partyID)
	if err == sql.ErrNoRows {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("查询队伍归属失败: %w", err)
	}
	return true, partyID, nil
}

// Leave 离开匹配队列；以队伍入队时整队移出并清理临时队伍。
// 不在队列中返回 404。
func (s *matchmakingService) Leave(ctx context.Context, uid int64) error {
	var partyID sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		"SELECT party_id FROM matchmaking_queue WHERE user_uid = ?", uid,
	).Scan(&partyID)
	if err == sql.ErrNoRows {
		return apperr.New(apperr.CodeMCAQueueNotJoined, "未在匹配队列中")
	}
	if err != nil {
		return fmt.Errorf("查询排队记录失败: %w", err)
	}

	var res sql.Result
	if partyID.Valid {
		res, err = s.db.ExecContext(ctx,
			"DELETE FROM matchmaking_queue WHERE party_id = ?", partyID.Int64,
		)
	} else {
		res, err = s.db.ExecContext(ctx,
			"DELETE FROM matchmaking_queue WHERE user_uid = ?", uid,
		)
	}
	if err != nil {
		return fmt.Errorf("离开匹配队列失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("离开匹配队列失败: %w", err)
	}
	if n == 0 {
		return apperr.New(apperr.CodeMCAQueueNotJoined, "未在匹配队列中")
	}
	if partyID.Valid {
		// 整队离队即清理临时队伍（成员级联移除）。
		if _, err := s.db.ExecContext(ctx,
			"DELETE FROM matchmaking_parties WHERE id = ?", partyID.Int64,
		); err != nil {
			return fmt.Errorf("清理队伍失败: %w", err)
		}
	}
	metrics.Default.Inc(metrics.MatchmakingLeaveTotal, n)
	return nil
}

// Status 查询用户排队状态与本人相关的近期成局记录（最多 10 局）。
func (s *matchmakingService) Status(ctx context.Context, uid int64) (*MatchmakingStatus, error) {
	st := &MatchmakingStatus{RecentGroups: []FormedGroup{}}

	var entry QueueEntry
	var partyID sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		"SELECT user_uid, match_type, rank_score, party_id, enqueued_at FROM matchmaking_queue WHERE user_uid = ?", uid,
	).Scan(&entry.UID, &entry.MatchType, &entry.RankScore, &partyID, &entry.EnqueuedAt)
	if err == nil {
		st.InQueue = true
		if partyID.Valid {
			entry.PartyID = partyID.Int64
		}
		st.QueueEntry = &entry
	} else if err != sql.ErrNoRows {
		return nil, fmt.Errorf("查询排队状态失败: %w", err)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT g.id, g.match_type, g.formed_at
		 FROM matchmaking_groups g
		 JOIN matchmaking_group_members gm ON gm.group_id = g.id
		 WHERE gm.user_uid = ?
		 ORDER BY g.formed_at DESC, g.id DESC LIMIT 10`,
		uid,
	)
	if err != nil {
		return nil, fmt.Errorf("查询成局记录失败: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var g FormedGroup
		if err := rows.Scan(&g.GroupID, &g.MatchType, &g.FormedAt); err != nil {
			return nil, fmt.Errorf("解析成局记录失败: %w", err)
		}
		st.RecentGroups = append(st.RecentGroups, g)
	}

	for i := range st.RecentGroups {
		members, err := s.groupMembers(ctx, st.RecentGroups[i].GroupID)
		if err != nil {
			return nil, err
		}
		st.RecentGroups[i].Members = members
	}
	if err := s.attachRoomsAndJoinTargets(ctx, st.RecentGroups); err != nil {
		return nil, err
	}

	stats, err := s.queueStats(ctx)
	if err != nil {
		return nil, err
	}
	st.QueueStats = stats
	if s.cfg.BedWars != nil {
		row, err := s.activeBedWarsRoom(ctx, uid)
		if err != nil {
			return nil, err
		}
		st.BedWarsRooms = true
		st.ActiveAssignment = s.desktopRoom(row)
		if row != nil {
			st.BedWarsGroupID = row.groupID
		} else {
			err := s.db.QueryRowContext(ctx, `SELECT group_id FROM matchmaking_active_room_members WHERE user_uid = ?`, uid).
				Scan(&st.BedWarsGroupID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
	}
	return st, nil
}

// queueStats 全局队列规模统计（只读）：排队玩家数、队伍数（按 party
// 计，单人不计）、平均等待时长（秒，数据库侧计算避免时区偏差）。
func (s *matchmakingService) queueStats(ctx context.Context) (QueueStats, error) {
	var stats QueueStats
	var avgWait float64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COUNT(DISTINCT party_id), COALESCE(AVG(TIMESTAMPDIFF(SECOND, enqueued_at, NOW())), 0)
		 FROM matchmaking_queue`,
	).Scan(&stats.Players, &stats.Parties, &avgWait)
	if err != nil {
		return QueueStats{}, fmt.Errorf("查询队列统计失败: %w", err)
	}
	stats.AverageWaitSeconds = int64(math.Round(avgWait))
	return stats, nil
}

// attachRoomsAndJoinTargets 为成局记录附加房间与游戏服务器地址：
// 房间层启用时优先用该成局的活跃预占（子服地址取自清单、附房间名），
// 无活跃预占（未绑定/已过期/子服移出清单）回落全局 join_target 且不带
// 房间；未启用房间层时保持旧行为（仅全局 join_target）。
func (s *matchmakingService) attachRoomsAndJoinTargets(ctx context.Context, groups []FormedGroup) error {
	if !s.cfg.RoomInventoryEnabled() {
		s.attachJoinTarget(groups)
		return nil
	}
	if len(groups) == 0 {
		return nil
	}

	bindings, err := s.activeRoomBindings(ctx, groups)
	if err != nil {
		return err
	}
	for i := range groups {
		if b, ok := bindings[groups[i].GroupID]; ok {
			if srv, ok := s.cfg.FindServer(b.serverName); ok {
				groups[i].Room = b.roomName
				groups[i].JoinTarget = &JoinTarget{Host: srv.Host, Port: srv.Port}
				continue
			}
		}
		if s.cfg.JoinTarget.Configured() {
			groups[i].JoinTarget = &JoinTarget{Host: s.cfg.JoinTarget.Host, Port: s.cfg.JoinTarget.Port}
		}
	}
	return nil
}

// roomBinding 单条活跃房间预占。
type roomBinding struct {
	serverName string
	roomName   string
}

// activeRoomBindings 批量查询给定成局的活跃房间预占（group_id → 绑定）。
func (s *matchmakingService) activeRoomBindings(ctx context.Context, groups []FormedGroup) (map[int64]roomBinding, error) {
	placeholders := make([]string, len(groups))
	args := make([]any, 0, len(groups)+1)
	for i, g := range groups {
		placeholders[i] = "?"
		args = append(args, g.GroupID)
	}
	args = append(args, s.cfg.RoomReservationTTLSeconds)
	rows, err := s.db.QueryContext(ctx,
		`SELECT group_id, server_name, room_name FROM matchmaking_room_bindings
		 WHERE group_id IN (`+strings.Join(placeholders, ",")+`)
		   AND TIMESTAMPDIFF(SECOND, reserved_at, NOW()) < ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("查询房间预占失败: %w", err)
	}
	defer rows.Close()

	out := make(map[int64]roomBinding, len(groups))
	for rows.Next() {
		var groupID int64
		var b roomBinding
		if err := rows.Scan(&groupID, &b.serverName, &b.roomName); err != nil {
			return nil, fmt.Errorf("解析房间预占失败: %w", err)
		}
		out[groupID] = b
	}
	return out, rows.Err()
}

// attachJoinTarget 为成局记录附加游戏服务器地址（仅当配置了
// matchmaking.join_target 时）；未配置则字段省略，客户端行为不变。
func (s *matchmakingService) attachJoinTarget(groups []FormedGroup) {
	if !s.cfg.JoinTarget.Configured() {
		return
	}
	jt := &JoinTarget{Host: s.cfg.JoinTarget.Host, Port: s.cfg.JoinTarget.Port}
	for i := range groups {
		groups[i].JoinTarget = jt
	}
}

func (s *matchmakingService) groupMembers(ctx context.Context, groupID int64) ([]GroupMember, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT user_uid, team_id, rank_score, party_id FROM matchmaking_group_members WHERE group_id = ? ORDER BY id",
		groupID,
	)
	if err != nil {
		return nil, fmt.Errorf("查询成局成员失败: %w", err)
	}
	defer rows.Close()

	members := []GroupMember{}
	for rows.Next() {
		var m GroupMember
		var partyID sql.NullInt64
		if err := rows.Scan(&m.UID, &m.TeamID, &m.RankScore, &partyID); err != nil {
			return nil, fmt.Errorf("解析成局成员失败: %w", err)
		}
		if partyID.Valid {
			m.PartyID = partyID.Int64
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// Assignment 按玩家 UUID 查询当前有效成局分配（契约 1.9.0/1.9.1，代理路由
// 端点 GET /api/matchmaking/assignment/{uuid} 的业务实现）。
//
// 有效性：玩家最近一次成局在同时满足以下两点时视为有效分配——
//  1. 未被结算消费：matches 中不存在引用该成局的记录
//     （matches.matchmaking_group_id，v3 迁移落库）；
//  2. 未过期：formed_at 距今不超过 assignment_ttl_seconds
//     （数据库侧 TIMESTAMPDIFF 计算，与引擎同口径，避免时区偏差）。
//
// 过期或已结算一律回 assigned=false，不回退到更早的成局。
// HRPAuth 未知的 UUID 与"无分配"路由等价（1.9.1）：同样回
// assigned=false，调用方无需分支 404；仅解析本身失败（服务不可达、
// 凭据不可用）才以类型化错误返回。
// 信任边界与对局上报一致：uid 只来自 HRPAuth 解析结果。
func (s *matchmakingService) Assignment(ctx context.Context, uuid string) (*MatchAssignment, error) {
	uid, err := resolveUUID(ctx, s.authClient, s.redis, uuid)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrUserNotFound):
			// 未知 UUID = 无分配（1.9.1）：路由调用方不需要 404。
			return &MatchAssignment{Assigned: false}, nil
		case errors.Is(err, auth.ErrServiceAuth):
			return nil, apperr.New(apperr.CodeOAuthHRPAuthDown,
				"Armorial 服务凭据不可用，无法解析玩家身份")
		default:
			return nil, apperr.New(apperr.CodeOAuthHRPAuthDown,
				fmt.Sprintf("解析玩家 (uuid: %s) 身份失败", uuid))
		}
	}
	return s.assignmentForUID(ctx, uid, "")
}

// AssignmentForProfile 按 Minecraft profile UUID 查询 BedWars 分配。
// Yggdrasil 的 profile-owner 查询不缓存；解析出 Core 账号后，还要求
// 当前 BedWars 房间席位绑定的 profile 与查询值完全一致，避免同一账号
// 的另一角色被代理误路由进正在进行的对局。
func (s *matchmakingService) AssignmentForProfile(ctx context.Context, profileUUID string) (*MatchAssignment, error) {
	if s.cfg.BedWars == nil {
		// Deployments without managed BedWars retain the legacy UUID lookup.
		return s.Assignment(ctx, profileUUID)
	}
	compact, ok := normalizeCompactUUID(profileUUID)
	if !ok {
		return &MatchAssignment{Assigned: false}, nil
	}
	uid, err := resolveMinecraftProfileOwner(ctx, s.authClient, s.redis, compact)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrUserNotFound):
			return &MatchAssignment{Assigned: false}, nil
		case errors.Is(err, auth.ErrServiceAuth):
			return nil, apperr.New(apperr.CodeOAuthHRPAuthDown,
				"Armorial 服务凭据不可用，无法解析 Minecraft profile 身份")
		default:
			return nil, apperr.New(apperr.CodeOAuthHRPAuthDown,
				fmt.Sprintf("解析 Minecraft profile (uuid: %s) 身份失败", compact))
		}
	}
	return s.assignmentForUID(ctx, uid, compact)
}

func (s *matchmakingService) assignmentForUID(ctx context.Context, uid int64, expectedProfile string) (*MatchAssignment, error) {
	if s.cfg.BedWars != nil {
		row, err := s.activeBedWarsRoom(ctx, uid)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return &MatchAssignment{Assigned: false}, nil
		}
		if expectedProfile != "" && row.profileUUID != expectedProfile {
			return &MatchAssignment{Assigned: false}, nil
		}
		srv, ok := s.cfg.FindServer(row.server)
		if !ok {
			return &MatchAssignment{Reason: AssignmentReasonNoRoom}, nil
		}
		return &MatchAssignment{
			Assigned: true, GroupID: row.groupID, MatchType: row.matchType, FormedAt: row.formedAt,
			TeamID: row.team, Room: row.room, Server: row.server, RoomState: row.state,
			RosterSize: row.rosterSize, ProfileUUID: row.profileUUID,
			JoinTarget: &JoinTarget{Host: srv.Host, Port: srv.Port},
		}, nil
	}
	var groupID int64
	var matchType, formedAt, teamID string
	err := s.db.QueryRowContext(ctx,
		`SELECT g.id, g.match_type, g.formed_at, gm.team_id
		 FROM matchmaking_group_members gm
		 JOIN matchmaking_groups g ON g.id = gm.group_id
		 WHERE gm.user_uid = ?
		 ORDER BY g.formed_at DESC, g.id DESC LIMIT 1`, uid).
		Scan(&groupID, &matchType, &formedAt, &teamID)
	if err == sql.ErrNoRows {
		return &MatchAssignment{Assigned: false}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("查询最近成局失败: %w", err)
	}

	var consumed int
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM matches WHERE matchmaking_group_id = ?", groupID).
		Scan(&consumed); err != nil {
		return nil, fmt.Errorf("查询成局结算状态失败: %w", err)
	}
	if consumed > 0 {
		return &MatchAssignment{Assigned: false}, nil
	}

	var expired int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM matchmaking_groups
		 WHERE id = ? AND TIMESTAMPDIFF(SECOND, formed_at, NOW()) >= ?`,
		groupID, s.cfg.AssignmentTTLSeconds).
		Scan(&expired); err != nil {
		return nil, fmt.Errorf("查询成局有效期失败: %w", err)
	}
	if expired > 0 {
		return &MatchAssignment{Assigned: false}, nil
	}

	asn := &MatchAssignment{
		Assigned:  true,
		GroupID:   groupID,
		MatchType: matchType,
		FormedAt:  formedAt,
		TeamID:    teamID,
	}

	// 房间层（契约 1.10.0）：有效分配必须能同时给出子服地址与房间，
	// 否则如实回"无可用房间"，绝不给出过期或虚构的房间。
	if s.cfg.RoomInventoryEnabled() {
		var serverName, roomName string
		err := s.db.QueryRowContext(ctx,
			`SELECT server_name, room_name FROM matchmaking_room_bindings
			 WHERE group_id = ? AND TIMESTAMPDIFF(SECOND, reserved_at, NOW()) < ?`,
			groupID, s.cfg.RoomReservationTTLSeconds).
			Scan(&serverName, &roomName)
		if err == sql.ErrNoRows {
			return &MatchAssignment{Assigned: false, Reason: AssignmentReasonNoRoom}, nil
		}
		if err != nil {
			return nil, fmt.Errorf("查询房间预占失败: %w", err)
		}
		srv, ok := s.cfg.FindServer(serverName)
		if !ok {
			// 绑定的子服已不在清单中（配置变更）：同样如实回报。
			return &MatchAssignment{Assigned: false, Reason: AssignmentReasonNoRoom}, nil
		}
		asn.Room = roomName
		asn.JoinTarget = &JoinTarget{Host: srv.Host, Port: srv.Port}
		return asn, nil
	}

	if s.cfg.JoinTarget.Configured() {
		asn.JoinTarget = &JoinTarget{Host: s.cfg.JoinTarget.Host, Port: s.cfg.JoinTarget.Port}
	}
	return asn, nil
}

// QueueDepth 按模式统计队列深度。
func (s *matchmakingService) QueueDepth(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT match_type, COUNT(*) FROM matchmaking_queue GROUP BY match_type",
	)
	if err != nil {
		return nil, fmt.Errorf("查询队列深度失败: %w", err)
	}
	defer rows.Close()
	depth := make(map[string]int64)
	for rows.Next() {
		var matchType string
		var n int64
		if err := rows.Scan(&matchType, &n); err != nil {
			return nil, fmt.Errorf("解析队列深度失败: %w", err)
		}
		depth[matchType] = n
	}
	return depth, rows.Err()
}

// errNoRoomAvailable 房间层下成局时无可用房间（哨兵错误）：
// formGroups 据此停止本轮该模式的成局（玩家留在队列等待房间释放），
// 不是故障。
var errNoRoomAvailable = errors.New("no available room")

// MatchmakingEngine 后台匹配引擎：周期性移除超时排队并按分差窗口成局。
//
// 匹配单位：单人或整队（party）。队伍成员必定进入同一成局并分配在同一
// 队伍（team）内；成局按模式各队人数装满为止。超时与等待时长一律在
// 数据库侧计算（NOW()/TIMESTAMPDIFF），避免驱动时区偏差。
//
// 并发安全：成局事务以"按 id 删除队列行并校验影响行数"作竞态守卫，
// 行数不符即回滚（另一实例已抢先成局）。队列存于 MySQL，进程重启后
// 由首轮 tick 按超时规则清理，天然恢复。
type MatchmakingEngine struct {
	db  *sql.DB
	cfg config.MatchmakingConfig
}

// NewMatchmakingEngine 创建匹配引擎。
func NewMatchmakingEngine(db *sql.DB, cfg config.MatchmakingConfig) *MatchmakingEngine {
	return &MatchmakingEngine{db: db, cfg: cfg}
}

// Start 启动后台匹配循环：先立即执行一轮（进程重启后及时清理超时
// 条目），随后按周期执行，随 ctx 取消退出。
func (e *MatchmakingEngine) Start(ctx context.Context) {
	go func() {
		if err := e.Tick(ctx); err != nil {
			log.Printf("匹配引擎首轮 tick 失败: %v", err)
		}
		ticker := time.NewTicker(time.Duration(e.cfg.TickSeconds) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := e.Tick(ctx); err != nil {
					log.Printf("匹配引擎 tick 失败: %v", err)
				}
			}
		}
	}()
}

// Tick 执行一轮匹配：先移除超时条目、释放过期房间预占，再逐模式尝试成局。
func (e *MatchmakingEngine) Tick(ctx context.Context) error {
	res, err := e.db.ExecContext(ctx,
		"DELETE FROM matchmaking_queue WHERE TIMESTAMPDIFF(SECOND, enqueued_at, NOW()) >= ?",
		e.cfg.QueueTimeoutSeconds,
	)
	if err != nil {
		return fmt.Errorf("移除超时排队失败: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		metrics.Default.Inc(metrics.QueueTimeoutRemovedTotal, n)
	}
	// 房间层：释放超过 TTL 未被结算消费的预占（数据库侧计时，
	// 与引擎其余时序同口径）。
	if e.cfg.RoomInventoryEnabled() {
		relRes, err := e.db.ExecContext(ctx,
			`DELETE FROM matchmaking_room_bindings WHERE TIMESTAMPDIFF(SECOND, reserved_at, NOW()) >= ?
			 AND group_id NOT IN (SELECT group_id FROM matchmaking_room_lifecycle)`,
			e.cfg.RoomReservationTTLSeconds,
		)
		if err != nil {
			return fmt.Errorf("释放过期房间预占失败: %w", err)
		}
		if n, err := relRes.RowsAffected(); err == nil && n > 0 {
			metrics.Default.Inc(metrics.RoomsExpiredTotal, n)
		}
	}
	if e.cfg.BedWars != nil {
		if err := e.expireBedWarsRooms(ctx); err != nil {
			return err
		}
	}
	for _, mode := range e.cfg.Modes {
		if err := e.formGroups(ctx, mode); err != nil {
			return fmt.Errorf("模式 %s 匹配失败: %w", mode.MatchType, err)
		}
	}
	return nil
}

// ratingWindow 计算等待 waited 时长后的分差窗口：
// 基础窗口 + 每分钟增长，封顶最大窗口。
func (e *MatchmakingEngine) ratingWindow(waited time.Duration) int {
	w := float64(e.cfg.BaseRatingWindow) + waited.Minutes()*float64(e.cfg.RatingWindowGrowthPerMinute)
	if w > float64(e.cfg.MaxRatingWindow) {
		w = float64(e.cfg.MaxRatingWindow)
	}
	return int(w)
}

type queueRow struct {
	ID            int64
	UID           int64
	RankScore     int
	PartyID       int64 // 0 = 单人
	WaitedSeconds int64
}

// matchUnit 匹配单位：单人或整队。
type matchUnit struct {
	rows    []queueRow
	rating  int // 单人=个人分；队伍=成员平均分
	waited  int64
	partyID int64
}

// formGroups 对单个模式反复成局，直到剩余队列无法凑满一局。
//
// 贪心策略：以等待最久的单位为轴，窗口取其等待时长对应的分差窗口；
// 在窗口内的单位按等待时长优先装入各队（队伍必须整队装入同一 team），
// 装满模式所需的全部 team 即成局。
func (e *MatchmakingEngine) formGroups(ctx context.Context, mode config.MatchMode) error {
	need := mode.TotalPlayers()
	for {
		rows, err := e.db.QueryContext(ctx,
			`SELECT id, user_uid, rank_score, COALESCE(party_id, 0), TIMESTAMPDIFF(SECOND, enqueued_at, NOW()) AS waited_seconds
			 FROM matchmaking_queue WHERE match_type = ?
			 ORDER BY enqueued_at ASC, rank_score DESC`,
			mode.MatchType,
		)
		if err != nil {
			return fmt.Errorf("查询队列失败: %w", err)
		}
		queue := make([]queueRow, 0, need)
		for rows.Next() {
			var r queueRow
			if err := rows.Scan(&r.ID, &r.UID, &r.RankScore, &r.PartyID, &r.WaitedSeconds); err != nil {
				rows.Close()
				return fmt.Errorf("解析队列条目失败: %w", err)
			}
			queue = append(queue, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("遍历队列失败: %w", err)
		}

		if len(queue) < need {
			return nil
		}

		units := buildUnits(queue)
		// 轴：等待最久（其次评分更高）。
		sort.SliceStable(units, func(i, j int) bool {
			if units[i].waited != units[j].waited {
				return units[i].waited > units[j].waited
			}
			return units[i].rating > units[j].rating
		})

		window := e.ratingWindow(time.Duration(units[0].waited) * time.Second)
		candidates := make([]*matchUnit, 0, len(units))
		for i := range units {
			diff := units[i].rating - units[0].rating
			if diff < 0 {
				diff = -diff
			}
			if diff <= window {
				candidates = append(candidates, &units[i])
			}
		}

		selected := packUnits(candidates, mode.TeamSizes)
		if selected == nil {
			return nil // 窗口内装不满，等待窗口放宽或新成员入队
		}

		if err := e.commitGroup(ctx, mode, selected); err != nil {
			if errors.Is(err, errNoRoomAvailable) {
				// 无可用房间：本轮停止该模式成局，玩家留在队列，
				// 等待预占被结算或 TTL 释放后下一轮再试。
				metrics.Default.Inc(metrics.RoomlessFormationsBlocked, 1)
				return nil
			}
			return err
		}
	}
}

// buildUnits 将队列行聚合为匹配单位（同 party_id 的行合并为一队）。
func buildUnits(queue []queueRow) []matchUnit {
	var units []matchUnit
	partyIndex := make(map[int64]int) // party_id → units 下标
	for _, r := range queue {
		if r.PartyID != 0 {
			if idx, ok := partyIndex[r.PartyID]; ok {
				u := &units[idx]
				u.rows = append(u.rows, r)
				u.waited = maxInt64(u.waited, r.WaitedSeconds)
				continue
			}
			partyIndex[r.PartyID] = len(units)
			units = append(units, matchUnit{rows: []queueRow{r}, waited: r.WaitedSeconds, partyID: r.PartyID})
			continue
		}
		units = append(units, matchUnit{rows: []queueRow{r}, waited: r.WaitedSeconds})
	}
	for i := range units {
		sum := 0
		for _, r := range units[i].rows {
			sum += r.RankScore
		}
		units[i].rating = (sum + len(units[i].rows)/2) / len(units[i].rows)
	}
	return units
}

// packedUnit 装箱结果：被选中的单位及其分配的队伍下标。
type packedUnit struct {
	unit    *matchUnit
	teamIdx int
}

// packUnits 贪心装箱：按候选顺序把单位装入各队（单位不可拆分）。
// 装满全部队伍返回装箱结果；装不满返回 nil。
func packUnits(candidates []*matchUnit, teamSizes []int) []packedUnit {
	remaining := make([]int, len(teamSizes))
	copy(remaining, teamSizes)
	var packed []packedUnit
	for _, u := range candidates {
		size := len(u.rows)
		for ti := range remaining {
			if remaining[ti] >= size {
				remaining[ti] -= size
				packed = append(packed, packedUnit{unit: u, teamIdx: ti})
				break
			}
		}
	}
	for _, n := range remaining {
		if n != 0 {
			return nil
		}
	}
	return packed
}

// commitGroup 在单个事务内写入成局记录、移出队列并清理已成局的队伍。
// 并发守卫：删除队列行后校验影响行数，不符即回滚。
func (e *MatchmakingEngine) commitGroup(ctx context.Context, mode config.MatchMode, packed []packedUnit) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务失败: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx,
		"INSERT INTO matchmaking_groups (match_type) VALUES (?)", mode.MatchType,
	)
	if err != nil {
		return fmt.Errorf("写入成局记录失败: %w", err)
	}
	groupID, _ := res.LastInsertId()

	rowCount := 0
	partyIDs := make(map[int64]bool)
	for _, p := range packed {
		teamID := string(rune('A' + p.teamIdx))
		for _, r := range p.unit.rows {
			var partyArg any
			if p.unit.partyID != 0 {
				partyArg = p.unit.partyID
				partyIDs[p.unit.partyID] = true
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO matchmaking_group_members (group_id, user_uid, team_id, rank_score, party_id, profile_uuid) VALUES (?, ?, ?, ?, ?, (SELECT profile_uuid FROM matchmaking_queue WHERE id = ?))",
				groupID, r.UID, teamID, r.RankScore, partyArg, r.ID,
			); err != nil {
				return fmt.Errorf("写入成局成员失败: %w", err)
			}
			rowCount++
		}
	}

	ids := make([]string, 0, rowCount)
	args := make([]any, 0, rowCount)
	for _, p := range packed {
		for _, r := range p.unit.rows {
			ids = append(ids, "?")
			args = append(args, r.ID)
		}
	}
	delRes, err := tx.ExecContext(ctx,
		"DELETE FROM matchmaking_queue WHERE id IN ("+strings.Join(ids, ",")+")", args...,
	)
	if err != nil {
		return fmt.Errorf("移出队列失败: %w", err)
	}
	if n, _ := delRes.RowsAffected(); n != int64(rowCount) {
		// 并发竞态：队列行已被其他实例处理，放弃本次成局。
		return nil
	}

	for partyID := range partyIDs {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM matchmaking_parties WHERE id = ?", partyID,
		); err != nil {
			return fmt.Errorf("清理已成交队伍失败: %w", err)
		}
	}

	// 房间层（契约 1.10.0，决策 3C）：成局即预占一个房间。
	// 无房可占则整局回滚（队列行随之恢复），玩家留待下轮。
	if e.cfg.RoomInventoryEnabled() {
		if err := e.reserveRoom(ctx, tx, groupID, mode); err != nil {
			return err
		}
	}
	if e.cfg.BedWars != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO matchmaking_room_lifecycle (group_id, join_deadline)
			VALUES (?, NOW() + INTERVAL 5 MINUTE)`, groupID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO matchmaking_active_room_members (user_uid, group_id)
			SELECT user_uid, group_id FROM matchmaking_group_members WHERE group_id = ? ORDER BY user_uid`, groupID); err != nil {
			var dup *gomysql.MySQLError
			if errors.As(err, &dup) && dup.Number == 1062 {
				return errNoRoomAvailable
			}
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交事务失败: %w", err)
	}
	metrics.Default.Inc(metrics.GroupsFormedPrefix+mode.MatchType, 1)
	return nil
}

// reserveRoom 在成局事务内为 group 从静态清单预占一个空闲房间。
//
// 按清单顺序取第一个"容量够且无活跃绑定"的房间；(server_name,
// room_name) 主键从结构上保证并发下同一房间只能被一个 group 抢到
// （竞争失败者得 1062，继续尝试下一间）。全部房间不可用则返回
// errNoRoomAvailable。过期但未及清理的绑定按"已占"对待，至多延迟
// 一个 tick 释放，不影响正确性。
func (e *MatchmakingEngine) reserveRoom(ctx context.Context, tx *sql.Tx, groupID int64, mode config.MatchMode) error {
	need := mode.TotalPlayers()
	for _, srv := range e.cfg.Servers {
		for _, room := range srv.Rooms {
			if room.Capacity < need {
				continue
			}
			_, err := tx.ExecContext(ctx,
				"INSERT INTO matchmaking_room_bindings (server_name, room_name, group_id) VALUES (?, ?, ?)",
				srv.Name, room.Name, groupID,
			)
			if err == nil {
				metrics.Default.Inc(metrics.RoomsReservedTotal, 1)
				return nil
			}
			var me *gomysql.MySQLError
			if errors.As(err, &me) && me.Number == 1062 {
				continue // 房间已被占（含并发刚被占），尝试下一间
			}
			return fmt.Errorf("预占房间失败: %w", err)
		}
	}
	return errNoRoomAvailable
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

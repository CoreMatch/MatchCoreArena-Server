package service

import (
	"context"
	"errors"
	"regexp"
	"strings"

	goredis "github.com/redis/go-redis/v9"

	"MatchCoreArena-Server/internal/apperr"
	"MatchCoreArena-Server/internal/auth"
)

var compactUUIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

// normalizeCompactUUID accepts the compact or hyphenated UUID spellings and
// returns the canonical 32-character lowercase form.
func normalizeCompactUUID(value string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(value))
	if len(v) == 36 && v[8] == '-' && v[13] == '-' && v[18] == '-' && v[23] == '-' {
		v = strings.ReplaceAll(v, "-", "")
	}
	if !compactUUIDPattern.MatchString(v) {
		return "", false
	}
	return v, true
}

// resolveMinecraftProfileOwner maps a Minecraft profile UUID to its live
// owning Core account UID through Yggdrasil, then through Armorial's Core
// account lookup. The profile-owner read is deliberately not cached because
// a profile can be deleted or rebound.
func resolveMinecraftProfileOwner(ctx context.Context, client *auth.Client, redis *goredis.Client, profileUUID string) (int64, error) {
	compact, ok := normalizeCompactUUID(profileUUID)
	if !ok {
		return 0, auth.ErrUserNotFound
	}
	if client == nil {
		return 0, auth.ErrServiceAuth
	}
	ownerCoreUUID, err := client.LookupProfileOwner(ctx, compact)
	if err != nil {
		return 0, err
	}
	return resolveUUID(ctx, client, redis, ownerCoreUUID)
}

func profileOwnerLookupError(err error) error {
	switch {
	case errors.Is(err, auth.ErrUserNotFound):
		return apperr.New(apperr.CodeMCABedWarsProfileNotOwned,
			"the selected Minecraft profile is unknown or not active for this Armorial account")
	case errors.Is(err, auth.ErrServiceAuth), errors.Is(err, auth.ErrUpstream):
		return apperr.New(apperr.CodeOAuthHRPAuthDown,
			"could not verify Minecraft profile ownership with Yggdrasil")
	default:
		return apperr.New(apperr.CodeOAuthHRPAuthDown,
			"could not verify Minecraft profile ownership with Yggdrasil")
	}
}

// requireProfileBinding validates and normalizes the caller-selected
// Minecraft profile when managed BedWars is enabled. Other deployments
// preserve their existing behavior and ignore the optional field.
func (s *matchmakingService) requireProfileBinding(ctx context.Context, uid int64, raw string) (string, error) {
	if s.cfg.BedWars == nil {
		return "", nil
	}
	if strings.TrimSpace(raw) == "" {
		return "", apperr.New(apperr.CodeMCABedWarsProfileRequired,
			"select a Minecraft profile in SamuelClient before joining BedWars")
	}
	profile, ok := normalizeCompactUUID(raw)
	if !ok {
		return "", apperr.New(apperr.CodeMCABedWarsProfileNotOwned,
			"invalid Minecraft profile UUID")
	}
	ownerUID, err := resolveMinecraftProfileOwner(ctx, s.authClient, s.redis, profile)
	if err != nil {
		return "", profileOwnerLookupError(err)
	}
	if ownerUID != uid {
		return "", apperr.New(apperr.CodeMCABedWarsProfileNotOwned,
			"the selected Minecraft profile does not belong to the signed-in Armorial account")
	}
	return profile, nil
}

// revalidateBoundProfile verifies that a profile already bound to a BedWars
// group seat is still live and owned by that member.
func (s *matchmakingService) revalidateBoundProfile(ctx context.Context, uid int64, profileUUID string) (string, error) {
	profile, ok := normalizeCompactUUID(profileUUID)
	if !ok {
		return "", apperr.New(apperr.CodeMCABedWarsProfileUnavailable,
			"the Minecraft profile bound to this BedWars assignment is unavailable")
	}
	ownerUID, err := resolveMinecraftProfileOwner(ctx, s.authClient, s.redis, profile)
	if err != nil {
		if errors.Is(err, auth.ErrServiceAuth) || errors.Is(err, auth.ErrUpstream) {
			return "", apperr.New(apperr.CodeOAuthHRPAuthDown,
				"could not verify the bound Minecraft profile with Yggdrasil")
		}
		return "", apperr.New(apperr.CodeMCABedWarsProfileUnavailable,
			"the Minecraft profile bound to this BedWars assignment is no longer owned by this account")
	}
	if ownerUID != uid {
		return "", apperr.New(apperr.CodeMCABedWarsProfileUnavailable,
			"the Minecraft profile bound to this BedWars assignment is no longer owned by this account")
	}
	return profile, nil
}

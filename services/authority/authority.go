// Package authority is the single source of truth for permission levels.
//
// Before this package existed the AI layer compared the stored group role to
// the literal "admin" and therefore treated a QQ group owner as an ordinary
// member. The community layer already had the full six-level ladder. Both
// layers now use the same constants and the same live role lookup; AI promotes
// a QQ group owner to LevelSuper because the product rule is owner == super.
package authority

import (
	"gobot/core"
	"gobot/store/perm"
)

// Permission levels. LevelOwner is the QQ group-owner rung in the community
// ladder (display/menu semantics). AI promotes owners to LevelSuper, see
// LevelOf below.
const (
	LevelMember     = 0
	LevelGroupAdmin = 20
	LevelBackend    = 30
	LevelOwner      = 40
	LevelSuper      = 50
	LevelMaster     = 60
)

// Source explains where a level came from. It is only for observability and
// never replaces the level check itself.
type Source string

const (
	SourceMember         Source = "member"
	SourceMaster         Source = "master"
	SourceConfigured     Source = "configured_admin"
	SourceGlobalRole     Source = "global_role"
	SourceGroupRole      Source = "group_role"
	SourceChatOwner      Source = "owner"
	SourceChatGroupAdmin Source = "group_admin"
)

// RoleLevel converts a QQ group role string into the community ladder.
// This is the only place in the tree that knows the platform role names.
func RoleLevel(role string) int {
	switch role {
	case "owner":
		return LevelOwner
	case "admin":
		return LevelGroupAdmin
	}
	return LevelMember
}

// FetchGroupRole returns the live QQ role for a group member.
//
// It deliberately performs no caching: a group owner can be transferred and an
// owner account can be stolen, so every authority decision must re-read the
// platform record. Callers must treat an error as "no elevated role".
func FetchGroupRole(bot *core.Bot, groupID, userID string) (string, bool) {
	if bot == nil || groupID == "" || userID == "" {
		return "", false
	}
	client, ok := bot.Sender.(core.GroupAdminClient)
	if !ok {
		return "", false
	}
	info, err := client.GetGroupMemberInfo(groupID, userID)
	if err != nil || info == nil {
		return "", false
	}
	role, _ := info["role"].(string)
	return role, role != ""
}

// LevelOf is the unified authorization ladder used by AI, file, plugin and
// approval code. isMaster must come from the transport-authenticated event;
// this function also re-checks MasterID so a caller cannot hand in a claim.
//
// QQ group owners are returned as LevelSuper so they are bit-for-bit equal to
// a bot.admin_ids hit, as required by the product rule "owner == super".
func LevelOf(bot *core.Bot, permissions *perm.Store, ev *core.Event, isMaster bool) (int, Source) {
	if ev != nil && ev.UserID != "" && bot != nil && bot.Cfg != nil && bot.Cfg.Bot.MasterID == ev.UserID {
		isMaster = true
	}
	if ev == nil || ev.UserID == "" {
		return LevelMember, SourceMember
	}
	if isMaster {
		return LevelMaster, SourceMaster
	}

	level := LevelMember
	source := SourceMember
	set := func(v int, s Source) {
		if v > level {
			level, source = v, s
		}
	}

	if bot != nil && bot.Cfg != nil {
		for _, admin := range bot.Cfg.Bot.AdminIDs {
			if admin == ev.UserID {
				set(LevelSuper, SourceConfigured)
				break
			}
		}
	}

	if permissions != nil {
		if role, err := permissions.GetUserRole(ev.UserID); err == nil {
			switch role {
			case perm.RoleOwner, perm.RoleAdmin:
				set(LevelSuper, SourceGlobalRole)
			}
		}
		if ev.IsGroup() {
			if role, err := permissions.GetGroupRole(ev.GroupID, ev.UserID); err == nil {
				switch role {
				case perm.RoleOwner:
					set(LevelSuper, SourceGroupRole)
				case perm.RoleAdmin:
					set(LevelBackend, SourceGroupRole)
				}
			}
		}
	}

	if ev.IsGroup() {
		if role, ok := FetchGroupRole(bot, ev.GroupID, ev.UserID); ok {
			switch RoleLevel(role) {
			case LevelOwner:
				// Product rule: QQ group owner has exactly super authority.
				set(LevelSuper, SourceChatOwner)
			case LevelGroupAdmin:
				set(LevelGroupAdmin, SourceChatGroupAdmin)
			}
		}
	}
	return level, source
}
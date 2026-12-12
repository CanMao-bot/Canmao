package ai

import (
	"sync"
	"testing"

	"gobot/store/perm"
)

// roleSender 在真实 securitySender 的发送能力之上补一个可控的群成员身份表。
type roleSender struct {
	*securitySender
	mu    sync.Mutex
	roles map[string]string // groupID + "/" + userID -> owner/admin/member
}

func newRoleSender(base *securitySender) *roleSender {
	return &roleSender{securitySender: base, roles: map[string]string{}}
}

func (s *roleSender) setRole(groupID, userID, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roles[groupID+"/"+userID] = role
}

func (s *roleSender) roleOf(groupID, userID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.roles[groupID+"/"+userID]
}

func (s *roleSender) GetGroupMemberInfo(groupID, userID string) (map[string]interface{}, error) {
	return map[string]interface{}{"role": s.roleOf(groupID, userID)}, nil
}

func (s *roleSender) GetGroupMemberList(string) ([]map[string]interface{}, error) {
	return nil, nil
}
func (s *roleSender) SetGroupBan(string, string, int) error { return nil }
func (s *roleSender) SetGroupKick(string, string) error    { return nil }

// 同一个用户在三种来源下必须拿到逐位相等的超管等级:
// QQ 群主 (实时查询) / bot.admin_ids / perm 全局管理员。
func TestOwnerConfiguredAndGlobalAdminShareSuperLevel(t *testing.T) {
	s := securityFixture(t)
	base := s.bot.Sender.(*securitySender)
	rs := newRoleSender(base)
	s.bot.SetSender(rs)
	defer s.bot.SetSender(base)

	rs.setRole("G", "qq-owner", "owner")
	if err := s.perm.SetUserRole("global-admin", perm.RoleOwner); err != nil {
		t.Fatal(err)
	}

	levels := map[string]userLevel{}
	for name, uid := range map[string]string{
		"qq-owner":     "qq-owner",
		"bot-admin":    "2", // securityFixture 的 bot.admin_ids
		"global-admin": "global-admin",
	} {
		levels[name] = s.levelOf(s.bot, securityEvent(uid, "G", ""), false)
	}
	if levels["qq-owner"] != levelSuper || levels["bot-admin"] != levelSuper || levels["global-admin"] != levelSuper {
		t.Fatalf("三种来源必须都是 levelSuper, got %+v", levels)
	}
	if levels["qq-owner"] != levels["bot-admin"] || levels["bot-admin"] != levels["global-admin"] {
		t.Fatalf("三种来源等级不相等: %+v", levels)
	}

	if lvl := s.levelOf(s.bot, securityEvent("1", "G", ""), true); lvl != levelMaster {
		t.Fatalf("主人级别 = %v, want levelMaster", lvl)
	}
	if lvl := s.levelOf(s.bot, securityEvent("member", "G", ""), false); lvl != levelMember {
		t.Fatalf("普通成员级别 = %v, want levelMember", lvl)
	}
}

// 群主身份每次实时查询: 平台降级后下一次判断必须立刻回落, 不能缓存成永久授权。
func TestOwnerLevelIsReadLiveNotCached(t *testing.T) {
	s := securityFixture(t)
	base := s.bot.Sender.(*securitySender)
	rs := newRoleSender(base)
	s.bot.SetSender(rs)
	defer s.bot.SetSender(base)

	ev := securityEvent("3", "G", "")
	rs.setRole("G", "3", "owner")
	if lvl := s.levelOf(s.bot, ev, false); lvl != levelSuper {
		t.Fatalf("群主应为 levelSuper, got %v", lvl)
	}
	rs.setRole("G", "3", "member")
	if lvl := s.levelOf(s.bot, ev, false); lvl != levelMember {
		t.Fatalf("降级后仍被缓存为高权限: %v", lvl)
	}
	// 群主身份是群内身份, 换一个群不能继承。
	rs.setRole("G", "3", "owner")
	if lvl := s.levelOf(s.bot, securityEvent("3", "OTHER", ""), false); lvl != levelMember {
		t.Fatalf("群主身份泄漏到其他群: %v", lvl)
	}
}

// 群管处置目标保护: 主人/群主/QQ 管理/配置管理员都不能被禁言或移出。
func TestModerationTargetProtectionIncludesOwnerAndGroupAdmin(t *testing.T) {
	s := securityFixture(t)
	base := s.bot.Sender.(*securitySender)
	rs := newRoleSender(base)
	s.bot.SetSender(rs)
	defer s.bot.SetSender(base)

	rs.setRole("G", "owner", "owner")
	rs.setRole("G", "qq-admin", "admin")
	rs.setRole("G", "member", "member")
	for _, uid := range []string{"1", "2", "owner", "qq-admin"} {
		if got := s.moderationTargetError("G", uid); got == "" {
			t.Fatalf("受保护目标 %s 未被拦截", uid)
		}
	}
	if got := s.moderationTargetError("G", "member"); got != "" {
		t.Fatalf("普通成员不应被目标保护拦截: %s", got)
	}
}

// QQ 群管理员按 community 口径是 20 档, 不能因为以前叫 admin 就当成超管。
func TestQQGroupAdminIsNotSuper(t *testing.T) {
	s := securityFixture(t)
	base := s.bot.Sender.(*securitySender)
	rs := newRoleSender(base)
	s.bot.SetSender(rs)
	defer s.bot.SetSender(base)

	rs.setRole("G", "4", "admin")
	if lvl := s.levelOf(s.bot, securityEvent("4", "G", ""), false); lvl != levelGroupAdmin {
		t.Fatalf("QQ 群管理级别 = %v, want levelGroupAdmin", lvl)
	}
}
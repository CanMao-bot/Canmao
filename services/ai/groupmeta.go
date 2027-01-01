package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"gobot/core"
	"gobot/services/authority"
)

// groupMetaTTL 群 meta 信息缓存时长
const groupMetaTTL = 10 * time.Minute

// groupMetaMaxAdmins 环境信息里列出的管理员最大人数
const groupMetaMaxAdmins = 8

// selfID 机器人的账号标识; 适配层未提供时为空串。
func (s *Service) selfID() string {
	if getter, ok := s.bot.Sender.(core.SelfMemberGetter); ok {
		return getter.SelfID()
	}
	return ""
}

// selfMemberID 机器人在指定群内的成员标识, 未知时为空串。
func (s *Service) selfMemberID(groupID string) string {
	if getter, ok := s.bot.Sender.(core.SelfMemberGetter); ok {
		return getter.SelfMemberID(groupID)
	}
	return ""
}

// ownerIdentityTxt 主人/管理员的身份说明(供 AI 上下文感知, 避免自主操作误伤)
func (s *Service) ownerIdentityTxt() string {
	var parts []string
	if m := s.bot.Cfg.Bot.MasterID; m != "" {
		parts = append(parts, "主人(最高权限): "+m)
	}
	if len(s.bot.Cfg.Bot.AdminIDs) > 0 {
		parts = append(parts, "管理员: "+strings.Join(s.bot.Cfg.Bot.AdminIDs, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return "=== 权限身份 ===\n" + strings.Join(parts, "。") +
		"。\n自主执行任何涉及禁言、移出成员等群管理操作时, 绝不能对主人和管理员执行。"
}

// roleText 群成员身份中文
func roleText(role string) string {
	switch role {
	case "owner":
		return "群主"
	case "admin":
		return "管理员"
	default:
		return "成员"
	}
}

func int64From(v interface{}) int64 {
	switch n := v.(type) {
	case json.Number:
		id, _ := n.Int64()
		return id
	case float64:
		return int64(n)
	case int64:
		return n
	case string:
		id, _ := strconv.ParseInt(n, 10, 64)
		return id
	}
	return 0
}

// memberDisplay 群成员展示名
func memberDisplay(m map[string]interface{}) string {
	if nick, _ := m["nickname"].(string); nick != "" {
		return nick
	}
	id, _ := m["user_id"].(string)
	return id
}

// groupMetaOf 群 meta 信息: 自己的群身份 + 群主/管理员名单(缓存 10 分钟, 低调注入)
func (s *Service) groupMetaOf(groupID string) string {
	s.groupMu.Lock()
	if s.groupMetas == nil {
		s.groupMetas = map[string]cachedGroupMeta{}
	}
	if c, ok := s.groupMetas[groupID]; ok && time.Since(c.at) < groupMetaTTL {
		text := c.text
		s.groupMu.Unlock()
		return text
	}
	s.groupMu.Unlock()

	text := s.fetchGroupMeta(groupID)

	s.groupMu.Lock()
	s.groupMetas[groupID] = cachedGroupMeta{text: text, at: time.Now()}
	s.groupMu.Unlock()
	return text
}

func (s *Service) fetchGroupMeta(groupID string) string {
	gac, ok := s.bot.Sender.(core.GroupAdminClient)
	if !ok {
		return ""
	}
	selfMember := s.selfMemberID(groupID)
	var info map[string]interface{}
	if selfMember != "" {
		info, _ = gac.GetGroupMemberInfo(groupID, selfMember)
	}
	list, _ := gac.GetGroupMemberList(groupID)
	return formatGroupMeta(selfMember, info, list)
}

func formatGroupMeta(selfID string, info map[string]interface{}, list []map[string]interface{}) string {
	var b strings.Builder

	// 自己在群里的身份
	if info != nil {
		role, _ := info["role"].(string)
		b.WriteString("你的群身份: " + roleText(role) + "。")
	}

	// 群主/管理员名单(不含自己)
	if list != nil {
		var owners, admins []string
		adminTotal := 0
		for _, m := range list {
			role, _ := m["role"].(string)
			if authority.RoleLevel(role) < authority.LevelGroupAdmin {
				continue
			}
			uid, _ := m["user_id"].(string)
			if selfID != "" && uid == selfID {
				continue
			}
			item := fmt.Sprintf("%s(%s)", memberDisplay(m), uid)
			if authority.RoleLevel(role) == authority.LevelOwner {
				owners = append(owners, item)
			} else {
				adminTotal++
				if len(admins) < groupMetaMaxAdmins {
					admins = append(admins, item)
				}
			}
		}
		if len(owners) > 0 {
			b.WriteString(" 群主: " + strings.Join(owners, ", ") + "。")
		}
		if len(admins) > 0 {
			b.WriteString(" 管理员: " + strings.Join(admins, ", "))
			if adminTotal > len(admins) {
				b.WriteString(fmt.Sprintf(" 等%d人", adminTotal))
			}
			b.WriteString("。")
		}
	}
	return b.String()
}

// groupEnvironment 返回群名和群 meta。原生接口共用一个两秒的时限,
// 失败时沿用旧的缓存值, 避免环境信息拖慢正常回复。
func (s *Service) groupEnvironment(ctx context.Context, groupID string, wantMeta bool) (string, string) {
	client, ok := s.bot.Sender.(core.QQAPIClient)
	if !ok {
		meta := ""
		if wantMeta {
			meta = s.groupMetaOf(groupID)
		}
		return s.groupNameOf(groupID), meta
	}
	s.groupMu.Lock()
	nameCache, nameOK := s.groupNames[groupID]
	metaCache, metaOK := s.groupMetas[groupID]
	s.groupMu.Unlock()
	if !wantMeta {
		metaCache = cachedGroupMeta{}
	}
	needName := !nameOK || time.Since(nameCache.at) >= groupMetaTTL
	needMeta := wantMeta && (!metaOK || time.Since(metaCache.at) >= groupMetaTTL)
	if !needName && !needMeta {
		return nameCache.name, metaCache.text
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var info map[string]interface{}
	var members []map[string]interface{}
	var name map[string]interface{}
	var nameErr, infoErr, listErr error
	call := func(action string, params map[string]interface{}, dst interface{}) error {
		raw, err := client.CallQQAPI(ctx, action, params)
		if err != nil {
			return err
		}
		if rows, ok := dst.(*[]map[string]interface{}); ok {
			var page struct {
				Members []map[string]interface{} `json:"members"`
			}
			if err := json.Unmarshal(raw, &page); err != nil {
				return err
			}
			*rows = page.Members
			return nil
		}
		return decodeQQJSON(raw, dst)
	}
	if needName {
		wg.Add(1)
		go func() {
			defer wg.Done()
			nameErr = call("get_group_info", map[string]interface{}{"group_id": groupID}, &name)
		}()
	}
	if needMeta {
		selfMember := s.selfMemberID(groupID)
		if selfMember == "" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var state map[string]interface{}
				if infoErr = call("get_bot_group_state", map[string]interface{}{"group_id": groupID}, &state); infoErr == nil {
					info = map[string]interface{}{"role": state["member_role"]}
				}
			}()
		} else {
			wg.Add(1)
			go func() {
				defer wg.Done()
				infoErr = call("get_group_member_info", map[string]interface{}{"group_id": groupID, "user_id": selfMember}, &info)
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			listErr = call("get_group_member_list", map[string]interface{}{"group_id": groupID}, &members)
		}()
	}
	wg.Wait()
	s.groupMu.Lock()
	defer s.groupMu.Unlock()
	if s.groupNames == nil {
		s.groupNames = map[string]cachedGroupName{}
	}
	if s.groupMetas == nil {
		s.groupMetas = map[string]cachedGroupMeta{}
	}
	if needName {
		at := time.Now()
		if nameErr == nil {
			nameCache.name, _ = name["group_name"].(string)
		} else {
			at = at.Add(-groupMetaTTL + 15*time.Second)
		}
		nameCache.at = at
		s.groupNames[groupID] = nameCache
	}
	if needMeta {
		at := time.Now()
		if infoErr == nil && listErr == nil {
			metaCache.text = formatGroupMeta(s.selfMemberID(groupID), info, members)
		} else {
			at = at.Add(-groupMetaTTL + 15*time.Second)
		}
		metaCache.at = at
		s.groupMetas[groupID] = metaCache
	}
	return nameCache.name, metaCache.text
}

// registerMemberInfoTool 注册群成员信息查询工具。该接口可能需要平台授权。
func (s *Service) registerMemberInfoTool() {
	t := NewTool("get_member_info", "查询群成员的信息(昵称、身份、入群时间)。需要了解某个群成员的身份时使用。",
		map[string]*ToolParam{
			"user_id":  {Type: "string", Description: "成员标识"},
			"group_id": {Type: "string", Description: "群标识(可选, 默认当前群)"},
		}, []string{"user_id"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			uid := strArg(args, "user_id")
			if uid == "" {
				return "错误: 请提供有效的 user_id", nil
			}
			gid := strArg(args, "group_id")
			if gid == "" {
				if ev := core.EventFrom(ctx); ev != nil {
					gid = ev.GroupID
				}
			}
			if gid == "" {
				return "错误: 无法确定群, 请提供 group_id", nil
			}
			gac, ok := s.bot.Sender.(core.GroupAdminClient)
			if !ok {
				return "查询失败: 当前连接不支持", nil
			}
			info, err := gac.GetGroupMemberInfo(gid, uid)
			if err != nil {
				return "查询失败: " + err.Error(), nil
			}
			role, _ := info["role"].(string)
			return fmt.Sprintf("%s(标识:%s) 身份:%s", memberDisplay(info), uid, roleText(role)), nil
		})
	t.Risk = RiskLow
	s.tools = append(s.tools, t)
}

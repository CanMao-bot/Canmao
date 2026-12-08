//go:build ignore

// groupadmin 插件示例。与 echo 示例同理: 它是 .so 插件源码而不是独立程序,
// 必须以 package main 编译并在 .so 里导出 Plugin 符号, 由主程序通过 plugin.Open 加载,
// 所以没有也不需要 func main()。用 ignore 构建标签排除在常规构建之外, 需要时显式编译:
//
//	go build -buildmode=plugin -o groupadmin.so ./examples/groupadmin/main.go
package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"gobot/pluginapi"
)

// 群管理员插件: 提供禁言/解禁/移出成员/成员列表能力。
// 成员与群的标识是平台给出的字符串(openid), 不是 QQ 号。
type groupAdminPlugin struct {
	pluginapi.Base
	ga  pluginapi.GroupAdmin
	pm  pluginapi.Perm
	snd pluginapi.Sender
}

var Plugin = func() pluginapi.Plugin {
	return &groupAdminPlugin{}
}

func (g *groupAdminPlugin) Name() string { return "group-admin" }

func (g *groupAdminPlugin) Setup(caps *pluginapi.Capabilities) error {
	g.ga = caps.GroupAdmin
	g.pm = caps.Perm
	g.snd = caps.Sender
	return nil
}

// canAdmin 是否有管理权限: 主人 或 群管理员
func (g *groupAdminPlugin) canAdmin(groupID, userID string) bool {
	if g.pm == nil {
		return false
	}
	return g.pm.IsMaster(userID) || g.pm.IsGroupAdmin(groupID, userID)
}

func (g *groupAdminPlugin) OnEvent(ctx context.Context, ev *pluginapi.Event) (string, bool) {
	if !ev.IsGroup {
		return "", false
	}
	t := strings.TrimSpace(ev.Message)
	if !strings.HasPrefix(t, "/") {
		return "", false
	}
	if !g.canAdmin(ev.GroupID, ev.UserID) {
		return "无权限执行群管理操作", true
	}
	return g.dispatch(ev, t)
}

func (g *groupAdminPlugin) dispatch(ev *pluginapi.Event, t string) (string, bool) {
	cmd, arg := splitCmd(t)
	switch cmd {
	case "/ban": // /ban <成员标识> [分钟]
		return g.doBan(ev, arg)
	case "/unban": // /unban <成员标识>
		return g.doUnban(ev, arg)
	case "/kick": // /kick <成员标识>
		return g.doKick(ev, arg)
	case "/memberlist", "/成员列表":
		return g.doMemberList(ev)
	}
	return "", false
}

func (g *groupAdminPlugin) doBan(ev *pluginapi.Event, arg string) (string, bool) {
	fields := strings.Fields(arg)
	if len(fields) < 1 {
		return "用法: /ban <成员标识> [分钟(默认10)]", true
	}
	uid := fields[0]
	duration := 600
	if len(fields) > 1 {
		if m, err := strconv.Atoi(fields[1]); err == nil && m > 0 {
			duration = m * 60
		}
	}
	if err := g.ga.SetGroupBan(ev.GroupID, uid, duration); err != nil {
		return "禁言失败: " + err.Error(), true
	}
	return fmt.Sprintf("✅ 已禁言 %s (%d分钟)", uid, duration/60), true
}

func (g *groupAdminPlugin) doUnban(ev *pluginapi.Event, arg string) (string, bool) {
	uid := strings.TrimSpace(arg)
	if uid == "" {
		return "用法: /unban <成员标识>", true
	}
	if err := g.ga.SetGroupBan(ev.GroupID, uid, 0); err != nil {
		return "解除禁言失败: " + err.Error(), true
	}
	return fmt.Sprintf("✅ 已解除 %s 的禁言", uid), true
}

func (g *groupAdminPlugin) doKick(ev *pluginapi.Event, arg string) (string, bool) {
	uid := strings.TrimSpace(arg)
	if uid == "" {
		return "用法: /kick <成员标识>", true
	}
	if err := g.ga.SetGroupKick(ev.GroupID, uid); err != nil {
		return "移出失败: " + err.Error(), true
	}
	return fmt.Sprintf("✅ 已移出成员 %s", uid), true
}

func (g *groupAdminPlugin) doMemberList(ev *pluginapi.Event) (string, bool) {
	list, err := g.ga.GetGroupMemberList(ev.GroupID)
	if err != nil {
		return "获取成员列表失败: " + err.Error(), true
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("👥 群成员 %d 人:\n", len(list)))
	for _, m := range list {
		uid, _ := m["user_id"].(string)
		nick, _ := m["nickname"].(string)
		role, _ := m["role"].(string)
		roleMark := ""
		switch role {
		case "owner":
			roleMark = "👑"
		case "admin":
			roleMark = "🛡"
		}
		b.WriteString(fmt.Sprintf("%s %s (%s)\n", roleMark, nick, uid))
	}
	return b.String(), true
}

func (g *groupAdminPlugin) Tools() []pluginapi.Tool {
	return []pluginapi.Tool{
		{
			Name:        "group_ban",
			Description: "禁言指定成员一段时间(秒)",
			Risk:        4, // 极危, 仅主人
			Parameters: map[string]*pluginapi.Param{
				"group_id": {Type: "string", Description: "群的标识", Required: true},
				"user_id":  {Type: "string", Description: "被禁言成员的标识", Required: true},
				"duration": {Type: "integer", Description: "禁言秒数", Required: true},
			},
			Call: g.toolBan,
		},
		{
			Name:        "group_kick",
			Description: "将成员移出群",
			Risk:        4,
			Parameters: map[string]*pluginapi.Param{
				"group_id": {Type: "string", Description: "群的标识", Required: true},
				"user_id":  {Type: "string", Description: "被移出成员的标识", Required: true},
			},
			Call: g.toolKick,
		},
		{
			Name:        "group_member_list",
			Description: "获取群成员列表",
			Risk:        1,
			Parameters: map[string]*pluginapi.Param{
				"group_id": {Type: "string", Description: "群的标识", Required: true},
			},
			Call: g.toolMemberList,
		},
	}
}

// ---- AI 工具实现 ----

// strArg 读取字符串参数, 兼容模型以数字形式给出的值。
func strArg(args map[string]interface{}, key string) string {
	switch v := args[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func (g *groupAdminPlugin) toolBan(ctx context.Context, args map[string]interface{}) (string, error) {
	gid, uid := strArg(args, "group_id"), strArg(args, "user_id")
	dur := int(args["duration"].(float64))
	if err := g.ga.SetGroupBan(gid, uid, dur); err != nil {
		return "禁言失败: " + err.Error(), nil
	}
	return fmt.Sprintf("已禁言 %s %d秒", uid, dur), nil
}

func (g *groupAdminPlugin) toolKick(ctx context.Context, args map[string]interface{}) (string, error) {
	gid, uid := strArg(args, "group_id"), strArg(args, "user_id")
	if err := g.ga.SetGroupKick(gid, uid); err != nil {
		return "移出失败: " + err.Error(), nil
	}
	return fmt.Sprintf("已移出成员 %s", uid), nil
}

func (g *groupAdminPlugin) toolMemberList(ctx context.Context, args map[string]interface{}) (string, error) {
	gid := strArg(args, "group_id")
	list, err := g.ga.GetGroupMemberList(gid)
	if err != nil {
		return "获取失败: " + err.Error(), nil
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("群成员 %d 人:\n", len(list)))
	for _, m := range list {
		uid, _ := m["user_id"].(string)
		nick, _ := m["nickname"].(string)
		b.WriteString(fmt.Sprintf("- %s (%s)\n", nick, uid))
	}
	return b.String(), nil
}

// ---- 工具函数 ----

func splitCmd(text string) (cmd, arg string) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", ""
	}
	cmd = fields[0]
	if len(fields) > 1 {
		arg = strings.Join(fields[1:], " ")
	}
	return cmd, arg
}

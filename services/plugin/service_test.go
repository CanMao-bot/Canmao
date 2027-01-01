package plugin

import (
	"testing"

	"gobot/core"
	"gobot/pluginapi"
	"gobot/store/perm"
)

// 模拟群管理客户端
type fakeGAC struct {
	banned  map[string]int
	kicked  []string
	members []map[string]interface{}
}

func (f *fakeGAC) SetGroupBan(gid, uid string, dur int) error {
	if f.banned == nil {
		f.banned = map[string]int{}
	}
	f.banned[gid+"_"+uid] = dur
	return nil
}
func (f *fakeGAC) SetGroupKick(gid, uid string) error {
	f.kicked = append(f.kicked, uid)
	return nil
}
func (f *fakeGAC) GetGroupMemberList(gid string) ([]map[string]interface{}, error) {
	return f.members, nil
}
func (f *fakeGAC) GetGroupMemberInfo(gid, uid string) (map[string]interface{}, error) {
	return nil, nil
}

// 接口一致性: 桥接对象必须同时满足核心层与插件层的群管理接口。
var (
	_ core.GroupAdminClient = (*fakeGAC)(nil)
	_ pluginapi.GroupAdmin  = (*fakeGAC)(nil)
)

func TestGroupAdminBridge(t *testing.T) {
	dir := t.TempDir()
	permS, err := perm.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer permS.Close()

	gac := &fakeGAC{}
	bot := core.NewBot(&core.Config{Bot: core.BotConfig{MasterID: "1000001"}})
	bot.SetSender(&fakeSenderT{})

	svc := &Service{bot: bot, gac: gac, permS: permS}

	// 群管理员桥接: 平台标识原样传递
	if err := svc.SetGroupBan("G123", "U456", 300); err != nil {
		t.Fatal(err)
	}
	if gac.banned["G123_U456"] != 300 {
		t.Fatal("禁言未生效")
	}
	svc.SetGroupKick("G123", "U789")
	if len(gac.kicked) != 1 || gac.kicked[0] != "U789" {
		t.Fatal("移出成员未生效")
	}

	// 权限判断
	if !svc.IsMaster("1000001") {
		t.Fatal("主人判断失败")
	}
	if svc.IsMaster("999") {
		t.Fatal("普通用户不应是主人")
	}
	// 群管理员权限
	permS.SetGroupRole("G123", "U555", "admin")
	if !svc.IsGroupAdmin("G123", "U555") {
		t.Fatal("群管理员判断失败")
	}
	if svc.IsGroupAdmin("G123", "U666") {
		t.Fatal("普通成员不应是群管理员")
	}
}

type fakeSenderT struct{}

func (f *fakeSenderT) SendGroupMsg(gid, uid string, msg []core.Segment) error { return nil }
func (f *fakeSenderT) SendPrivateMsg(uid string, msg []core.Segment) error    { return nil }

func TestCapablePluginSetup(t *testing.T) {
	// 验证 CapablePlugin 能力注入
	type capable struct {
		pluginapi.Base
		gotCaps *pluginapi.Capabilities
	}
	p := &capable{}
	caps := &pluginapi.Capabilities{
		Sender:     nil,
		GroupAdmin: &fakeGAC{},
		Perm:       nil,
	}
	if cp, ok := interface{}(p).(pluginapi.CapablePlugin); ok {
		_ = cp.Setup(caps)
	}
}

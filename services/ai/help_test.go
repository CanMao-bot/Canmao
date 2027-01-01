package ai

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"gobot/core"
	"gobot/store/perm"
)

func newPermStore(t *testing.T, dir string) *perm.Store {
	t.Helper()
	st, err := perm.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRenderHelpLevels(t *testing.T) {
	cfg := coreCfgDefault()
	svc := &Service{cfg: cfg}

	member := svc.renderHelp(levelMember)
	if !strings.Contains(member, "基础命令") {
		t.Fatal("成员帮助应含基础命令")
	}
	if strings.Contains(member, "主人专属") {
		t.Fatal("成员帮助不应含主人专属")
	}
	if strings.Contains(member, "管理员命令") {
		t.Fatal("成员帮助不应含管理员命令")
	}

	admin := svc.renderHelp(levelGroupAdmin)
	if !strings.Contains(admin, "管理员命令") {
		t.Fatal("管理员帮助应含管理员命令")
	}
	if strings.Contains(admin, "主人专属") || strings.Contains(admin, "群主/超管命令") {
		t.Fatal("QQ 群管理帮助不应含群主/超管或主人专属")
	}
	if strings.Contains(admin, "/ai on") || strings.Contains(admin, "/ai off") || strings.Contains(admin, "/models") {
		t.Fatal("QQ 群管理帮助不应提供群主/超管能力")
	}

	super := svc.renderHelp(levelSuper)
	if !strings.Contains(super, "群主/超管命令") {
		t.Fatal("群主/超管帮助缺少对应分档")
	}
	if !strings.Contains(super, "/models") || !strings.Contains(super, "/ai on") || !strings.Contains(super, "/ai settings") || !strings.Contains(super, "/sched") {
		t.Fatal("群主/超管帮助缺少已开放能力")
	}
	if strings.Contains(super, "主人专属") || strings.Contains(super, "/provider") {
		t.Fatal("群主/超管帮助不应提供主人专属能力")
	}

	master := svc.renderHelp(levelMaster)
	if !strings.Contains(master, "主人专属") {
		t.Fatal("主人帮助应含主人专属")
	}
	if !strings.Contains(master, "/provider") {
		t.Fatal("主人帮助应含 provider 命令")
	}
	if !strings.Contains(master, "/grant") {
		t.Fatal("主人帮助应含 grant 命令")
	}
	if !strings.Contains(master, "/ai on") || !strings.Contains(master, "/ai settings") {
		t.Fatal("主人帮助缺少群AI独立设置")
	}
}

func TestLevelOf(t *testing.T) {
	dir := t.TempDir()
	bot := core.NewBot(&core.Config{
		Bot: core.BotConfig{MasterID: "1000001"},
		AI:  core.AIConfig{},
	})
	// perm store 需要真实初始化
	pst := newPermStore(t, dir)
	defer pst.Close()
	svc := &Service{perm: pst, bot: bot}

	masterEv := &core.Event{Type: "message", UserID: "1000001", DetailType: "private"}
	if lvl := svc.levelOf(bot, masterEv, true); lvl != levelMaster {
		t.Fatalf("主人级别 = %v, want levelMaster", lvl)
	}

	// 后台授权 (perm group admin) 是 30 档, 不再冒充超管。
	ev := &core.Event{Type: "message", UserID: "555", GroupID: "123", DetailType: "group"}
	pst.SetGroupRole("123", "555", "admin")
	if lvl := svc.levelOf(bot, ev, false); lvl != levelBackend {
		t.Fatalf("后台群管理级别 = %v, want levelBackend", lvl)
	}

	// 普通成员
	ev2 := &core.Event{Type: "message", UserID: "666", GroupID: "123", DetailType: "group"}
	if lvl := svc.levelOf(bot, ev2, false); lvl != levelMember {
		t.Fatalf("普通成员级别 = %v, want levelMember", lvl)
	}
}

// 平台使用 openid 标识用户, 任何人都能查看自己的标识, 以便配置主人; 不调用模型。
func TestWhoamiIsOpenToEveryoneWithoutAModel(t *testing.T) {
	s := securityFixture(t)
	s.cfg.Bot.Prefix = "/"
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		completeText(w, "这是模型的回答")
	})
	for _, ev := range []*core.Event{
		securityEvent("3", "", "/whoami"),
		securityEvent("3", "10", "/whoami"),
	} {
		ev.MemberID = "MEMBER"
		if !s.Handle(context.Background(), s.bot, ev) {
			t.Fatal("whoami was not handled", ev)
		}
		if reply := <-s.bot.Sender.(*securitySender).sent; !strings.Contains(reply, "你的用户标识: 3") || !strings.Contains(reply, "成员标识: MEMBER") || strings.Contains(reply, "用户标识: 1") {
			t.Fatal("whoami reply wrong", reply)
		}
	}
	// 前缀相同但不同的命令不会被误判为 whoami。
	s.Handle(context.Background(), s.bot, securityEvent("3", "", "/whoami_extra"))
	if reply := <-s.bot.Sender.(*securitySender).sent; strings.Contains(reply, "你的用户标识") {
		t.Fatal("unrelated command was treated as whoami", reply)
	}
}

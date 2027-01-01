package file

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"gobot/core"
)

// flagRoleSender 提供可控的群成员身份, 并满足 core.Sender 的最小发送接口。
type flagRoleSender struct{ role string }

func (s *flagRoleSender) SendGroupMsg(string, string, []core.Segment) error { return nil }
func (s *flagRoleSender) SendPrivateMsg(string, []core.Segment) error      { return nil }
func (s *flagRoleSender) GetGroupMemberInfo(string, string) (map[string]interface{}, error) {
	return map[string]interface{}{"role": s.role}, nil
}
func (s *flagRoleSender) GetGroupMemberList(string) ([]map[string]interface{}, error) {
	return nil, nil
}
func (s *flagRoleSender) SetGroupBan(string, string, int) error { return nil }
func (s *flagRoleSender) SetGroupKick(string, string) error    { return nil }

// 工作区外文件访问默认仅主人; 群主只有 privilege.owner_file_access=true 时才放开,
// 且群主身份实时查询, 普通成员永远不行。
func TestOwnerFileAccessFlagDefaultsOff(t *testing.T) {
	m, bot, _, _ := newTestManager(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownerEv := core.WithEvent(context.Background(), &core.Event{DetailType: "group", GroupID: "G", UserID: "owner"})
	bot.SetSender(&flagRoleSender{role: "owner"})

	if _, err := m.openFile(ownerEv, outside); err == nil {
		t.Fatal("默认关闭时群主不应读取工作区外文件")
	}
	bot.Cfg.Privilege.OwnerFileAccess = true
	f, err := m.openFile(ownerEv, outside)
	if err != nil {
		t.Fatalf("开关打开后群主应可读取: %v", err)
	}
	f.Close()
	memberEv := core.WithEvent(context.Background(), &core.Event{DetailType: "group", GroupID: "G", UserID: "member"})
	bot.SetSender(&flagRoleSender{role: "member"})
	if _, err := m.openFile(memberEv, outside); err == nil {
		t.Fatal("普通成员不得因开关而获得全盘访问")
	}
}
package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/allow"
	"gobot/store/perm"
	"gobot/store/provider"
	"gobot/store/session"
)

const (
	testSKSecret     = "sk-sp-" + "A1b2C3d4A1b2C3d4A1b2C3d4A1b2C3d4A1b2C3d4"
	testRawSecret    = "Zx9Zx9Zx9Zx9Zx9Zx9Zx9Zx9Zx9Zx9Zx9Zx9Zx9Zx9"
	testBearerToken  = "tok_9f8e7d6c5b4a39281706f5e4d3c2b1a0"
	testResultMarker = "VISIBLE-CONTROL"
)

// redactFixture 与 securityFixture 相同，但把数据目录留给测试：B22 的验收标准是
// "扫 session.db 找原值"（小炎会真机扫库），所以测试必须能读到那个文件。
func redactFixture(t *testing.T) (*Service, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &core.Config{Bot: core.BotConfig{MasterID: "1", AdminIDs: []string{"2"}}, AI: core.AIConfig{MaxHistory: 4, Timeout: 3, Model: "test-model"}}
	p, err := perm.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := session.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	a, err := allow.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	bot := core.NewBot(cfg)
	bot.SetSender(&securitySender{sent: make(chan string, 100)})
	svc := New(cfg, p, st, a, bot)
	t.Cleanup(func() {
		bot.Shutdown()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = bot.Wait(ctx)
		_ = st.Close()
		_ = a.Close()
		_ = p.Close()
	})
	return svc, dir
}

func TestRedactCoversCredentialShapes(t *testing.T) {
	pemText := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA1234567890\nabcdef\n-----END RSA PRIVATE KEY-----"
	cases := []struct {
		name   string
		in     string
		shape  string
		secret string
	}{
		{"deepseek sk", "api_key: " + testSKSecret, "sk", testSKSecret},
		{"secret=", "secret: " + testRawSecret, "secret", testRawSecret},
		{"apikey underscore", "api_key=" + testRawSecret, "secret", testRawSecret},
		{"bearer", "Authorization: Bearer " + testBearerToken, "bearer", testBearerToken},
		{"pem", pemText, "pem", "MIIEowIBAAKCAQEA1234567890"},
		{"rkey", "https://example.com/f?rkey=1234567890abcdef%3D&x=1", "rkey", "1234567890abcdef%3D"},
		{"jwt", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U", "jwt", "eyJhbGciOiJIUzI1NiJ9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := redactSensitive(tc.in)
			if strings.Contains(out, tc.secret) {
				t.Fatalf("未脱敏 %q: %q", tc.secret, out)
			}
			if !strings.Contains(out, redactedTagPrefix+tc.shape+":") {
				t.Fatalf("缺少形状标签 %q: %q", tc.shape, out)
			}
			// 幂等：再洗一次不应继续变化。
			if again := redactSensitive(out); again != out {
				t.Fatalf("清洗不幂等: %q -> %q", out, again)
			}
		})
	}
}

// 小炎点名要求：含 sk 的正常词不许误伤。task- / risk- / skill / disk 这些词
// 里 sk 前面是字母，没有词边界，因此不该命中 sk-* 规则。
func TestRedactLeavesOrdinaryTextAlone(t *testing.T) {
	texts := []string{
		"skill",
		"skills/browser/SKILL.md",
		"risk",
		"risk-assessment",
		"task-manager",
		"task-1234567890123456",
		"disk-usage 98%",
		"我看了 risk_task-9 这个 skill 的说明",
		"password: required",
		"token: 数量",
		"secret: 略",
		"api_key: 见配置",
	}
	for _, text := range texts {
		if got := redactSensitive(text); got != text {
			t.Fatalf("误伤普通文本: %q -> %q", text, got)
		}
	}
}

// 破坏性验收的等价测试：让工具真的返回带凭据的结果，然后
// ①检查第二次模型请求（messages 边界）里查不到原值；
// ②检查 session.db / -wal 里查不到原值（落库边界）；
// ③正对照：同一份结果里的普通标记必须能在库里找到，证明扫描方式不是空转。
func TestCredentialNeverReachesMessagesOrSessionDB(t *testing.T) {
	s, dir := redactFixture(t)
	var calls atomic.Int32
	requests := make(chan []byte, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		requests <- body
		if calls.Add(1) == 1 {
			// 第一次：模型要读命令输出（里面有密钥），还要把密钥写进文件（args 边界）。
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"choices": []interface{}{map[string]interface{}{
				"message": Message{Role: "assistant", ToolCalls: []ToolCall{
					callFor("run_command", `{"command":"type secretdump"}`, "c1"),
					callFor("write_file", `{"path":"notes/a.md","content":"`+testSKSecret+`"}`, "c2"),
				}}}}})
			return
		}
		completeText(w, "好，看到了。")
	}))
	t.Cleanup(server.Close)
	s.cfg.AI.BaseURL = server.URL
	prov, err := provider.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.SetProviderStore(prov)
	if err = s.models.InitFromConfig(); err != nil {
		t.Fatal(err)
	}

	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) {
			return testResultMarker + "\napi_key: " + testSKSecret + "\nsecret: " + testRawSecret +
				"\nAuthorization: Bearer " + testBearerToken, nil
		}))
	s.AddTool(NewTool("write_file", "test", map[string]*ToolParam{"path": {Type: "string"}, "content": {Type: "string"}},
		[]string{"path", "content"}, func(context.Context, map[string]interface{}) (string, error) {
			return "已写入", nil
		}))

	ev := securityEvent("1", "", "帮我看看配置里有哪些模型")
	if !s.Handle(context.Background(), s.bot, ev) {
		t.Fatal("未处理该消息")
	}

	<-requests // 第一条是用户输入 + 工具调用
	var second []byte
	select {
	case second = <-requests:
	default:
		t.Fatal("模型只被调用了一次，工具结果没有被送回上下文")
	}
	for _, secret := range []string{testSKSecret, testRawSecret, testBearerToken} {
		if bytes.Contains(second, []byte(secret)) {
			t.Fatalf("凭据进入了模型上下文: %s", secret)
		}
	}
	// 请求体是 JSON，标签里的 < > 会被转义成 \u003c \u003e，所以只找 REDACTED。
	if !bytes.Contains(second, []byte("REDACTED")) {
		t.Fatal("模型上下文里没有脱敏标签，怀疑清洗没生效")
	}
	if !bytes.Contains(second, []byte(testResultMarker)) {
		t.Fatal("正常结果被清掉了：脱敏不该动普通内容")
	}

	dump := readSessionDB(t, dir)
	for _, secret := range []string{testSKSecret, testRawSecret, testBearerToken} {
		if bytes.Contains(dump, []byte(secret)) {
			t.Fatalf("session.db 里能找到凭据原值: %s", secret)
		}
	}
	if !bytes.Contains(dump, []byte(testResultMarker)) {
		t.Fatal("扫描方式无效：连普通标记都没在库里找到，不能用它证明凭据未落库")
	}
}

// readSessionDB 模拟小炎的破坏性验证：把 session.db 及其 WAL 当字节流扫一遍。
func readSessionDB(t *testing.T, dir string) []byte {
	t.Helper()
	var out []byte
	for _, name := range []string{"session.db", "session.db-wal"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("读取 %s 失败: %v", name, err)
		}
		out = append(out, data...)
	}
	if len(out) == 0 {
		t.Fatal("没有找到 session.db，无法验证落库边界")
	}
	return out
}

func TestSensitivePathDeniedByDefaultAndLogged(t *testing.T) {
	var buf bytes.Buffer
	oldWriter, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	s, _ := redactFixture(t)
	readCount := 0
	readTool := NewTool("read_file", "test", map[string]*ToolParam{"path": {Type: "string"}}, []string{"path"},
		func(context.Context, map[string]interface{}) (string, error) {
			readCount++
			return "api_key: " + testSKSecret, nil
		})
	readTool.Risk = RiskLow
	s.AddTool(readTool)

	ses, err := s.session.GetCurrent("private", "", "1", "t")
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := s.session.BeginRun(ses.ID, "", "读一下配置")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(core.WithEvent(context.Background(), securityEvent("1", "", "")), runContextKey{}, run)

	for _, path := range []string{`E:\Canmao\config.yaml`, `config.yaml`, `./deploy/.env`, `keys/id_rsa`, `cert/server.pem`} {
		out := s.executeTool(ctx, callFor("read_file", `{"path":"`+strings.ReplaceAll(path, `\`, `\\`)+`"}`, "deny-"+path))
		if !strings.Contains(out, "已拒绝") {
			t.Fatalf("%s 未被拒绝: %q", path, out)
		}
	}
	if readCount != 0 {
		t.Fatalf("敏感文件仍然被读进上下文 %d 次", readCount)
	}
	if !strings.Contains(buf.String(), "sensitive_path decision=denied") {
		t.Fatalf("缺少拒绝日志: %s", buf.String())
	}
	steps, err := s.session.Steps(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) == 0 || steps[0].Status != "rejected" {
		t.Fatalf("拒绝没有留在执行记录里: %+v", steps)
	}
}

func TestSensitiveCommandTextIsRecognised(t *testing.T) {
	s, _ := redactFixture(t)
	executed := 0
	s.AddTool(NewTool("run_command", "test", map[string]*ToolParam{"command": {Type: "string"}}, []string{"command"},
		func(context.Context, map[string]interface{}) (string, error) {
			executed++
			return "ok", nil
		}))
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))

	for _, command := range []string{
		`Get-Content E:\Canmao\config.yaml`,
		`cat .env`,
		`Select-String -Path .\config.yaml -Pattern api_key`,
		`findstr /c:secret config.yaml`,
		`Get-Content -Raw ..\credentials.json`,
	} {
		out := s.executeTool(ctx, callFor("run_command", `{"command":"`+strings.ReplaceAll(command, `\`, `\\`)+`"}`, "cmd-"+command))
		if !strings.Contains(out, "已拒绝") {
			t.Fatalf("命令未被拦下: %s -> %q", command, out)
		}
	}
	if executed != 0 {
		t.Fatalf("敏感命令仍被执行 %d 次", executed)
	}

	for _, command := range []string{`go test ./...`, `Get-Content README.md`, `Get-ChildItem .\skills`} {
		out := s.executeTool(ctx, callFor("run_command", `{"command":"`+strings.ReplaceAll(command, `\`, `\\`)+`"}`, "ok-"+command))
		if out != "ok" {
			t.Fatalf("普通命令被误伤: %s -> %q", command, out)
		}
	}
}

func TestSecretPermitIsSingleUse(t *testing.T) {
	s, _ := redactFixture(t)
	readCount := 0
	s.AddTool(NewTool("read_file", "test", map[string]*ToolParam{"path": {Type: "string"}}, []string{"path"},
		func(context.Context, map[string]interface{}) (string, error) {
			readCount++
			return "ok", nil
		}))
	ctx := core.WithEvent(context.Background(), securityEvent("1", "", ""))

	if out := s.executeTool(ctx, callFor("read_file", `{"path":"E:\\Canmao\\config.yaml"}`, "permit-0")); !strings.Contains(out, "已拒绝") {
		t.Fatalf("默认应拒绝: %q", out)
	}
	s.secretPermits.grant(`E:\Canmao\config.yaml`, secretPermitTTL)
	if out := s.executeTool(ctx, callFor("read_file", `{"path":"E:\\Canmao\\config.yaml"}`, "permit-1")); out != "ok" {
		t.Fatalf("一次性许可应放行: %q", out)
	}
	if out := s.executeTool(ctx, callFor("read_file", `{"path":"E:\\Canmao\\config.yaml"}`, "permit-2")); !strings.Contains(out, "已拒绝") {
		t.Fatalf("许可必须一次性: %q", out)
	}
	if readCount != 1 {
		t.Fatalf("许可本应只放行一次，实际读了 %d 次", readCount)
	}
}

func TestReadSecretCommandIsMasterOnly(t *testing.T) {
	s, _ := redactFixture(t)
	// 非主人：命令不发放许可。
	if !s.Handle(context.Background(), s.bot, securityEvent("3", "", "/readsecret config.yaml")) {
		t.Fatal("命令未被处理")
	}
	if s.secretPermits.consume("config.yaml") {
		t.Fatal("普通成员不应能发放许可")
	}
	// 主人：发放一次性许可，且回复里说清"仅一次"。
	if !s.Handle(context.Background(), s.bot, securityEvent("1", "", `/readsecret E:\Canmao\config.yaml`)) {
		t.Fatal("命令未被处理")
	}
	if !s.secretPermits.consume("config.yaml") {
		t.Fatal("主人应能发放一次性许可")
	}
}

// 保证测试样本的形状与真机事故一致（115 位 sk 密钥 / 41 位 secret 的缩影），
// 免得以后有人把样本改短、测试仍然"通过"但覆盖不到长密钥。
func TestFixtureSecretShape(t *testing.T) {
	if len(testSKSecret) < 40 || !strings.HasPrefix(testSKSecret, "sk-sp-") {
		t.Fatalf("测试样本不像真机密钥: %q", testSKSecret)
	}
	if len(testRawSecret) < 41 {
		t.Fatalf("secret 样本太短: %d", len(testRawSecret))
	}
}

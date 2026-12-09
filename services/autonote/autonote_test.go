package autonote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gobot/store/notewm"
)

// ---- 测试夹具 ----

const sampleDraftJSON = `{"skip":false,"title":"构建代理设置","slug":"build-proxy","description":"把 GOPROXY 指向国内代理",
"tags":["构建","Go"],"project":"build","importance":2,"body":"## 结论\n使用 goproxy.cn。",
"index_line":"确定构建代理为 goproxy.cn"}`

type fakeModel struct {
	mu     sync.Mutex
	calls  int
	inputs []string
	fn     func(ctx context.Context, system, user string) (string, error)
}

func (f *fakeModel) Complete(ctx context.Context, system, user string) (string, error) {
	f.mu.Lock()
	f.calls++
	f.inputs = append(f.inputs, user)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, system, user)
	}
	return sampleDraftJSON, nil
}

func (f *fakeModel) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeModel) Inputs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.inputs))
	copy(out, f.inputs)
	return out
}

type logBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *logBuffer) logf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.buf, format+"\n", args...)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logBuffer) contains(sub string) bool { return strings.Contains(l.String(), sub) }

var fixedNow = time.Unix(1765200000, 0) // 测试内固定日期，避免跨天抖动

func newTestService(t *testing.T, mutate func(*Config)) (*Service, *fakeModel, *logBuffer) {
	t.Helper()
	model := &fakeModel{}
	logs := &logBuffer{}
	cfg := Config{
		Enabled:  true,
		Interval: 5,
		Root:     filepath.Join(t.TempDir(), "scopes"),
		Now:      func() time.Time { return fixedNow },
		Logf:     logs.logf,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	svc := New(cfg)
	svc.SetModel(model)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = svc.Stop(ctx)
	})
	return svc, model, logs
}

func makeTurns(n int) []Message {
	msgs := make([]Message, 0, n*2)
	for i := 1; i <= n; i++ {
		msgs = append(msgs,
			Message{Role: "user", Content: fmt.Sprintf("第%d轮：把构建脚本的 GOPROXY 改成 goproxy.cn，并确认 go test 全绿", i), Time: fixedNow.Unix()},
			Message{Role: "assistant", Content: fmt.Sprintf("第%d轮已完成：GOPROXY 指向 goproxy.cn，测试通过。", i), Time: fixedNow.Unix()},
		)
	}
	return msgs
}

func testScope() Scope { return Scope{Kind: "group", GroupID: "group-a"} }

func noteFiles(t *testing.T, root string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(root, "*", "daily", "*", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func indexFiles(t *testing.T, root string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(root, "*", "daily", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// waitSignal 只做死锁保护: 正常路径由 channel 事件驱动, 不用墙钟判断快慢。
// 超时说明被测代码没有发出预期事件, 直接失败而不是继续猜。
func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("等待 %s 超时（事件未发生）", what)
	}
}

// ---- 1. 主链路不被拖住 ----

func TestObserveIsNonBlockingAndBackground(t *testing.T) {
	svc, model, _ := newTestService(t, func(c *Config) { c.Interval = 5 })
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	model.fn = func(ctx context.Context, system, user string) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return sampleDraftJSON, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	msgs := makeTurns(5)
	// 第一次就带满 5 轮, 让 worker 真正进入模型调用; 后续提交只验证不阻塞。
	if !svc.Observe(Request{Scope: testScope(), SessionID: 1, Messages: msgs}) {
		t.Fatal("第 1 次提交失败")
	}
	// 先确认 worker 已进入模型调用并停住; 此时后续 Observe 若能返回, 就证明
	// 提交路径没有同步等待模型完成。
	waitSignal(t, entered, "worker 进入模型调用")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 2; i <= 5; i++ {
			if !svc.Observe(Request{Scope: testScope(), SessionID: 1, Messages: msgs[:i*2]}) {
				t.Errorf("第 %d 次提交失败", i)
			}
		}
	}()
	waitSignal(t, done, "模型被阻塞时的后续提交")
	if model.Count() != 1 {
		t.Fatalf("单 worker 应只取走一个任务, calls=%d", model.Count())
	}
	close(release)
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if model.Count() != 1 {
		t.Fatalf("后台应只蒸馏一次, calls=%d", model.Count())
	}
	if got := len(noteFiles(t, svc.cfg.Root)); got != 1 {
		t.Fatalf("应生成 1 篇笔记, got=%d", got)
	}
}

// ---- 2. 有界队列与丢弃策略 ----

func TestQueueOverflowDropsWithoutBlocking(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	svc, model, logs := newTestService(t, func(c *Config) {
		c.Interval = 1
		c.QueueSize = 1
	})
	model.fn = func(ctx context.Context, system, user string) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return `{"skip":true,"reason":"test"}`, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	msgs := makeTurns(1)
	svc.Observe(Request{Scope: testScope(), SessionID: 1, Messages: msgs})
	waitSignal(t, entered, "worker 取走第一个任务并停在模型调用")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 2; i <= 5; i++ {
			svc.Observe(Request{Scope: testScope(), SessionID: int64(i), Messages: msgs})
		}
	}()
	waitSignal(t, done, "队列满时的投递")
	if svc.Stats().Dropped == 0 {
		t.Fatal("队列满时应丢弃任务")
	}
	if !logs.contains("queue_full") || !logs.contains("WARN") {
		t.Fatalf("队列满应记 WARN, logs=%s", logs.String())
	}
	close(release)
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if svc.Stats().Dropped != 3 {
		t.Fatalf("应丢弃 3 个最旧任务, got=%d", svc.Stats().Dropped)
	}
}

// ---- 3. 水位、幂等与重启 ----

func TestWatermarkIdempotentAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(t.TempDir(), "scopes")
	wm, err := notewm.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Enabled: true, Interval: 5, Root: root, Now: func() time.Time { return fixedNow }, Logf: t.Logf}
	svc := New(cfg)
	model := &fakeModel{}
	svc.SetModel(model)
	svc.SetWatermarks(wm)

	msgs := makeTurns(10)
	res, err := svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 7, Messages: msgs[:10]})
	if err != nil || !res.Wrote {
		t.Fatalf("5 轮应生成 1 篇: res=%+v err=%v", res, err)
	}
	res, err = svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 7, Messages: msgs[:16]})
	if err != nil {
		t.Fatal(err)
	}
	if res.Wrote || res.Reason != "below_interval" {
		t.Fatalf("再处理 3 轮不应重复生成: %+v", res)
	}
	if got := len(noteFiles(t, root)); got != 1 {
		t.Fatalf("应只有 1 篇, got=%d", got)
	}

	// 模拟重启：新 Service + 新水位存储实例，指向同一目录。
	wm2, err := notewm.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	svc2 := New(cfg)
	model2 := &fakeModel{}
	svc2.SetModel(model2)
	svc2.SetWatermarks(wm2)

	res, err = svc2.Process(context.Background(), Request{Scope: testScope(), SessionID: 7, Messages: msgs[:16]})
	if err != nil || res.Wrote {
		t.Fatalf("重启后不应重复蒸馏: %+v err=%v", res, err)
	}
	res, err = svc2.Process(context.Background(), Request{Scope: testScope(), SessionID: 7, Messages: msgs})
	if err != nil || !res.Wrote {
		t.Fatalf("重启后继续处理新 2 轮应生成第 2 篇: %+v err=%v", res, err)
	}
	if got := len(noteFiles(t, root)); got != 2 {
		t.Fatalf("重启后应总共 2 篇, got=%d", got)
	}
	if model2.Count() != 1 {
		t.Fatalf("重启后只应为新增片段调用一次模型, got=%d", model2.Count())
	}
}

func TestHistoryCompactionResyncsWithoutDuplicates(t *testing.T) {
	svc, model, logs := newTestService(t, nil)
	msgs := makeTurns(5)
	if _, err := svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 3, Messages: msgs}); err != nil {
		t.Fatal(err)
	}
	// 模拟压缩：历史被替换成“摘要 + 最近一条”，旧消息全部消失。
	compacted := []Message{{Role: "system", Content: "摘要"}, {Role: "assistant", Content: "最近一条"}}
	res, err := svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 3, Messages: compacted})
	if err != nil {
		t.Fatal(err)
	}
	if res.Wrote || res.Reason != "history_compacted" {
		t.Fatalf("压缩后应重新对齐而不是重复产出: %+v", res)
	}
	if model.Count() != 1 {
		t.Fatalf("压缩不应触发额外模型调用, got=%d", model.Count())
	}
	if !logs.contains("resync") {
		t.Fatalf("应记录重新对齐, logs=%s", logs.String())
	}
}

// ---- 4. 闲聊跳过 ----

func TestChitChatSkipped(t *testing.T) {
	svc, model, logs := newTestService(t, nil)
	var msgs []Message
	for i := 0; i < 5; i++ {
		msgs = append(msgs,
			Message{Role: "user", Content: "哈哈哈😄", Time: fixedNow.Unix()},
			Message{Role: "assistant", Content: "😄", Time: fixedNow.Unix()},
		)
	}
	res, err := svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 9, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	if res.Wrote {
		t.Fatal("纯表情对话不应生成笔记")
	}
	if res.Reason == "" {
		t.Fatal("跳过应给出原因")
	}
	if model.Count() != 0 {
		t.Fatalf("跳过不应调用模型, calls=%d", model.Count())
	}
	if len(noteFiles(t, svc.cfg.Root)) != 0 {
		t.Fatal("不应写出任何笔记")
	}
	if !logs.contains("DEBUG") || !logs.contains("reason=") {
		t.Fatalf("跳过应记 DEBUG, logs=%s", logs.String())
	}
}

func TestSingleCharacterRepliesSkipped(t *testing.T) {
	svc, model, _ := newTestService(t, nil)
	var msgs []Message
	for i := 0; i < 6; i++ {
		msgs = append(msgs,
			Message{Role: "user", Content: "嗯", Time: fixedNow.Unix()},
			Message{Role: "assistant", Content: "在的。", Time: fixedNow.Unix()},
		)
	}
	res, err := svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 10, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	if res.Wrote || res.Reason != "too_short" {
		t.Fatalf("单字回复应跳过: %+v", res)
	}
	if model.Count() != 0 {
		t.Fatalf("跳过不应调用模型, calls=%d", model.Count())
	}
}

// ---- 5. 密钥不落地 ----

func TestSecretNeverReachesModelOrFile(t *testing.T) {
	const secret = "S3cr3tValue42"
	svc, model, _ := newTestService(t, nil)
	var msgs []Message
	for i := 0; i < 5; i++ {
		content := fmt.Sprintf("第%d轮：把 clientSecret=%s 填到配置里，然后跑一次发布流程", i, secret)
		msgs = append(msgs,
			Message{Role: "user", Content: content, Time: fixedNow.Unix()},
			Message{Role: "assistant", Content: "收到，clientSecret=" + secret + " 已写入配置并发布。", Time: fixedNow.Unix()},
		)
	}
	res, err := svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 11, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Wrote {
		t.Fatalf("应生成笔记: %+v", res)
	}
	for _, in := range model.Inputs() {
		if strings.Contains(in, secret) {
			t.Fatalf("密钥被送进模型: %s", in)
		}
	}
	for _, f := range noteFiles(t, svc.cfg.Root) {
		if body := readFile(t, f); strings.Contains(body, secret) {
			t.Fatalf("密钥落进笔记 %s", f)
		}
	}
	// 脱敏规则本身：只保留“位置”，不留值。
	redacted := redact("clientSecret=" + secret)
	if strings.Contains(redacted, secret) || !strings.Contains(redacted, "<已隐藏>") {
		t.Fatalf("脱敏结果不正确: %q", redacted)
	}
}

// ---- 6. 优雅停机 ----

func TestGracefulStopWaitsForInFlight(t *testing.T) {
	svc, model, _ := newTestService(t, func(c *Config) { c.Interval = 1 })
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	finished := make(chan struct{})
	model.fn = func(ctx context.Context, system, user string) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release // 故意忽略 ctx 的卡住模型, 由测试显式放行
		close(finished)
		return sampleDraftJSON, nil
	}
	svc.Start(context.Background())

	svc.Observe(Request{Scope: testScope(), SessionID: 1, Messages: makeTurns(1)})
	waitSignal(t, entered, "worker 进入在途模型调用")

	stopDone := make(chan error, 1)
	go func() { stopDone <- svc.Stop(context.Background()) }()
	waitSignal(t, svc.stopWait, "Stop 进入等待在途任务")
	select {
	case err := <-stopDone:
		t.Fatalf("在途任务尚未完成, Stop 不应返回: %v", err)
	default:
	}

	close(release)
	waitSignal(t, finished, "在途模型调用完成")
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("在途任务完成前 Stop 不应超时: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("在途任务完成后 Stop 仍未返回")
	}
	if model.Count() != 1 {
		t.Fatalf("在途蒸馏应完成, calls=%d", model.Count())
	}
}

func TestStopTimeoutIsLogged(t *testing.T) {
	svc, model, logs := newTestService(t, func(c *Config) { c.Interval = 1 })
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	finished := make(chan struct{})
	model.fn = func(ctx context.Context, system, user string) (string, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release // 故意忽略 ctx, 模拟卡住的模型
		close(finished)
		return `{"skip":true,"reason":"slow"}`, nil
	}
	svc.Start(context.Background())
	svc.Observe(Request{Scope: testScope(), SessionID: 1, Messages: makeTurns(1)})
	waitSignal(t, entered, "worker 进入卡住的模型调用")

	// 已过期的 deadline: 只验证 Stop 会遵守调用方的 ctx 并返回超时, 不靠等待。
	ctx, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	err := svc.Stop(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop 应返回超时, got=%v", err)
	}
	if !logs.contains("stop_timeout") {
		t.Fatalf("超时应记日志, logs=%s", logs.String())
	}
	close(release)
	waitSignal(t, finished, "卡住的 goroutine 结束")
	waitSignal(t, svc.done, "runLoop 退出")
}

func TestNoGoroutineLeakAfterStop(t *testing.T) {
	base := runtime.NumGoroutine()
	svc, _, _ := newTestService(t, func(c *Config) { c.Interval = 1 })
	svc.Start(context.Background())
	for i := 0; i < 3; i++ {
		svc.Observe(Request{Scope: testScope(), SessionID: int64(i), Messages: makeTurns(1)})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	// Stop 返回时 runLoop 已退出(done 已关闭); 再给调度器几次让出机会,
	// 不用 sleep 轮询墙钟。
	for i := 0; i < 1000 && runtime.NumGoroutine() > base+1; i++ {
		runtime.Gosched()
	}
	if now := runtime.NumGoroutine(); now > base+1 {
		t.Fatalf("Stop 后 goroutine 泄漏: base=%d now=%d", base, now)
	}
}

// ---- 7. 人工触发与自动路径共用 ----

func TestManualDistillBypassesInterval(t *testing.T) {
	svc, model, _ := newTestService(t, nil)
	msgs := makeTurns(2)
	res, err := svc.DistillNow(context.Background(), Request{Scope: testScope(), SessionID: 5, Messages: msgs, Manual: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Wrote {
		t.Fatalf("人工触发应忽略 5 轮阈值: %+v", res)
	}
	if model.Count() != 1 {
		t.Fatalf("应调用一次模型, got=%d", model.Count())
	}
	// 自动路径随后不应重复蒸馏同一段。
	res, err = svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 5, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	if res.Wrote {
		t.Fatal("自动路径不应重复产出")
	}
}

// ---- 8. 输入上限与解析 ----

func TestCapMessagesPrefersRecent(t *testing.T) {
	msgs := makeTurns(150) // 300 条
	capped, truncated := capMessages(msgs, 200, 12000)
	if !truncated {
		t.Fatal("应标记截断")
	}
	if len(capped) != 200 {
		t.Fatalf("应保留最近 200 条, got=%d", len(capped))
	}
	if capped[len(capped)-1].Content != msgs[len(msgs)-1].Content {
		t.Fatal("应保留最新的消息")
	}

	tiny, truncated := capMessages(makeTurns(3), 200, 50)
	if !truncated {
		t.Fatal("按字符截断也应标记")
	}
	if len(tiny) != 1 {
		t.Fatalf("字符预算不足时至少保留最新一条, got=%d", len(tiny))
	}
}

func TestParseDraft(t *testing.T) {
	d, err := parseDraft("```json\n{\"skip\":false,\"title\":\"标题\",\"body\":\"正文\"}\n```")
	if err != nil || d.Title != "标题" || d.Body != "正文" {
		t.Fatalf("围栏应被剥离: %+v err=%v", d, err)
	}
	d, err = parseDraft(`{"skip":true,"reason":"闲聊"}`)
	if err != nil || !d.Skip || d.Reason != "闲聊" {
		t.Fatalf("skip 应被识别: %+v err=%v", d, err)
	}
	if _, err := parseDraft(`{"skip":false}`); err == nil {
		t.Fatal("缺少标题/正文应报错以便重试")
	}
}

func TestRetryLimit(t *testing.T) {
	svc, model, logs := newTestService(t, func(c *Config) { c.Interval = 1 })
	model.fn = func(ctx context.Context, system, user string) (string, error) {
		return "", fmt.Errorf("模型炸了")
	}
	res, err := svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 12, Messages: makeTurns(1)})
	if err == nil {
		t.Fatalf("重试耗尽应返回错误: %+v", res)
	}
	if model.Count() != DefaultRetries+1 {
		t.Fatalf("应尝试 %d 次, got=%d", DefaultRetries+1, model.Count())
	}
	if !logs.contains("model_error") {
		t.Fatalf("失败应记 WARN, logs=%s", logs.String())
	}
	// 放弃后推进水位，下一轮不再为同一段重复烧额度。
	res, err = svc.Process(context.Background(), Request{Scope: testScope(), SessionID: 12, Messages: makeTurns(1)})
	if err != nil || res.Reason != "no_new_messages" {
		t.Fatalf("放弃后水位应已推进: %+v err=%v", res, err)
	}
}

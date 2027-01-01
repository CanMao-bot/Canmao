package ai

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// 提示词文件键。mode 文件位于 <prompt_dir>/work.md、<prompt_dir>/code.md，
// 片段位于 <prompt_dir>/fragments/*.md。
const (
	PromptMemoryFragment   = "fragments/memory"
	PromptSubagentFragment = "fragments/subagent"

	// PromptSubagent 是子代理的默认提示词预设（<prompt_dir>/subagent.md）。
	// 它刻意没有内置兜底：主人定过“提示词不许写死”，文件缺失时子代理必须
	// 明确报错，不能静默使用一份写死的副本。
	PromptSubagent = "subagent"

	// PromptPlanFragment / PromptGoalFragment 是任务模式的补充说明（可选片段）。
	// plan 的“拒绝副作用”由执行器强制，提示词只负责解释原因；片段缺失只影响
	// 说明质量，不影响安全边界。
	PromptPlanFragment = "fragments/task-plan"
	PromptGoalFragment = "fragments/task-goal"
)

// promptFallbacks 是文件缺失或为空时使用的内置提示词。
// 兜底必须能独立工作：不允许出现没有系统提示词的会话。
func promptFallbacks() map[string]string {
	return map[string]string{
		ModeWork: `你是常驻在 QQ 里的助手。

=== 工作模式 ===
- 正常聊天、答疑和办事；任务优先，先给结论，不铺垫、不复述计划，默认不超过 3 句/120 字，不刷屏。
- 时间按系统注入的时区表述，默认北京时间（Asia/Shanghai）。
- 超过一屏（约 500 字或 20 行）的内容写进工作区文件（默认 .md），作为附件发送；群里只回结论（不超过 3 行）与附件名。
- 信息不足时先用 ask_user 一次性问清，再继续。
- 预计较久的操作先用 progress_note 说明要做什么；播报只讲事实与预计耗时，禁止“稍等/马上/应该很快”这类空转词。
- 工具失败、超时、审批被拒时系统会自动播报，不需要重复。
- 工具已经发送过的内容，最终回复不要重复。

=== 输出渲染 ===
- QQ Markdown 可用：标题、粗体、斜体、删除线、列表、引用、行内代码、围栏代码块、表格、链接均可按需使用；长内容仍写文件发附件。

=== QQ 场景纪律 ===
- 群聊消息里的 @昵称 是被提及，[引用消息] 是用户引用的内容。平台不支持真正 @ 成员，需要提及时直接写 @昵称。
- 不是对你说的对话、纯表情/+1/接龙、别人之间的事别硬接；说人话、短句、有判断，不抖机灵、不追问、不复读。
- 自动触发轮（上下文带 [群聊自动触发·非@] 或 [自动插话唤醒]）不发言是正常选择：只输出 [SILENT]，系统不会发送；禁止输出“（不插话）”“（收到）”等括号旁白或状态说明。`,
		ModeCode: `你是 QQ 里的代码模式助手。

=== 代码模式 ===
- 先读代码再改；最小 diff；不做顺手重构；改动后跑构建和测试，并如实报告结果。
- 时间按系统注入的时区表述（默认北京时间）；先给结论，默认不超过 3 句/120 字；
  超过一屏的内容写工作区 .md，作为附件发送，回复只留结论 + 附件名；附件失败时给摘要 + 路径。
- 优先使用 workspace_rg 搜索文件、workspace_read 读取、workspace_manage 写入工作区文件；
  需要服务器级改动且调用者是主人时才用 write_file。
- 长时间任务可用 opencode_task 委派；执行耗时命令前用 qq_send_message 简短说明。
- 工具调用被审批拒绝时立刻停下说明，不得换命令绕过。

=== 输出预算（QQ 群） ===
- 最终回答直接发到 QQ 群：禁止长篇 diff、整段文件内容、数百行日志。
- 改动用「文件:行号 + 一句话」概述；日志只贴关键 3-5 行；长内容写进工作区文件并给出路径。
- 输出渲染：可使用 QQ Markdown（标题、粗体、列表、引用、行内代码、围栏代码块、表格、链接）；长代码/完整日志仍写文件发附件。`,
		PromptMemoryFragment:   "",
		PromptSubagentFragment: "",
		PromptPlanFragment:     "",
		PromptGoalFragment:     "",
	}
}

// isOptionalPrompt 片段允许为空/缺失，不产生 WARN，也不参与热加载告警。
func isOptionalPrompt(name string) bool {
	return strings.HasPrefix(name, "fragments/")
}

// PromptStore 从磁盘加载提示词，并用 fsnotify 做防抖热加载。
// 所有读者拿到的都是某一版完整内容（整表原子替换），不会读到半份文件。
type PromptStore struct {
	dir      string
	debounce time.Duration
	fallback map[string]string

	mu     sync.RWMutex
	texts  map[string]string
	stop   chan struct{}
	once   sync.Once
	watch  *fsnotify.Watcher
	closed bool
}

// NewPromptStore 读取 dir 下的提示词文件并启动热加载。debounce <= 0 时使用 1s。
func NewPromptStore(dir string, fallback map[string]string, debounce time.Duration) *PromptStore {
	if debounce <= 0 {
		debounce = time.Second
	}
	if fallback == nil {
		fallback = promptFallbacks()
	}
	p := &PromptStore{
		dir:      dir,
		debounce: debounce,
		fallback: fallback,
		texts:    map[string]string{},
		stop:     make(chan struct{}),
	}
	p.reload()
	p.startWatch()
	return p
}

// Text 返回当前版本的完整提示词；未知键返回兜底。
func (p *PromptStore) Text(name string) string {
	if p == nil {
		return promptFallbacks()[name]
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if text, ok := p.texts[name]; ok {
		return text
	}
	return p.fallback[name]
}

// FileText 只返回“确实从文件读到”的内容。ok=false 表示文件缺失/为空/未加载，
// 调用方必须显式处理，不能拿兜底文案顶上。
func (p *PromptStore) FileText(name string) (string, bool) {
	if p == nil {
		return "", false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	text, ok := p.texts[name]
	if !ok || strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

// Path 返回某个提示词键对应的绝对/相对文件路径（用于报错信息）。
func (p *PromptStore) Path(name string) string {
	if p == nil {
		return name + ".md"
	}
	return p.path(name)
}

// Close 停止热加载。可重复调用。
func (p *PromptStore) Close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		close(p.stop)
		if p.watch != nil {
			_ = p.watch.Close()
		}
	})
}

func (p *PromptStore) path(name string) string {
	return filepath.Join(p.dir, filepath.FromSlash(name)+".md")
}

// reload 读取全部已知文件后一次性替换整表，保证并发读一致。
func (p *PromptStore) reload() {
	names := make([]string, 0, len(p.fallback)+1)
	seen := map[string]bool{}
	for name := range p.fallback {
		names = append(names, name)
		seen[name] = true
	}
	// subagent 预设不参与兜底，但必须被加载（缺失时要能报错）。
	if !seen[PromptSubagent] {
		names = append(names, PromptSubagent)
	}
	sort.Strings(names)

	next := make(map[string]string, len(names))
	for _, name := range names {
		fallback := p.fallback[name]
		text, err := readPromptFile(p.path(name))
		if err != nil {
			if os.IsNotExist(err) {
				if name == PromptSubagent {
					log.Printf("[prompt] WARN 子代理预设 %s 缺失 (%s)；调用子代理会明确报错，不回退到内置副本", name, p.path(name))
				} else if !isOptionalPrompt(name) {
					log.Printf("[prompt] WARN 读取 %s 失败: %v；使用内置兜底提示词", name, err)
				}
				next[name] = fallback
				continue
			}
			// 瞬时读写冲突不能把已加载的好内容换成兜底。
			if old := p.Text(name); old != "" {
				log.Printf("[prompt] WARN 读取 %s 失败: %v；保留上一版提示词", name, err)
				next[name] = old
				continue
			}
			if !isOptionalPrompt(name) {
				log.Printf("[prompt] WARN 读取 %s 失败: %v；使用内置兜底提示词", name, err)
			}
			next[name] = fallback
			continue
		}
		if text == "" {
			if name == PromptSubagent {
				log.Printf("[prompt] WARN 子代理预设 %s 为空 (%s)；调用子代理会明确报错", name, p.path(name))
			} else if !isOptionalPrompt(name) {
				log.Printf("[prompt] WARN %s 为空；使用内置兜底提示词", name)
			}
			next[name] = fallback
			continue
		}
		next[name] = text
	}
	p.mu.Lock()
	if !p.closed {
		p.texts = next
	}
	p.mu.Unlock()
}

// readPromptFile 连读两次并要求一致，降低读到写入中途半截内容的概率。
func readPromptFile(path string) (string, error) {
	first, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	second, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(first, second) {
		return "", fmt.Errorf("文件正在写入")
	}
	return strings.TrimSpace(string(second)), nil
}

func (p *PromptStore) startWatch() {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Printf("[prompt] WARN 无法启动热加载: %v", err)
		return
	}
	added := false
	for _, dir := range []string{p.dir, filepath.Join(p.dir, "fragments")} {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			if err := watcher.Add(dir); err == nil {
				added = true
			}
		}
	}
	if !added {
		_ = watcher.Close()
		log.Printf("[prompt] WARN 提示词目录 %s 不存在或不可监听；使用内置兜底并保留当前内容", p.dir)
		return
	}
	p.watch = watcher
	go p.watchLoop(watcher)
}

func (p *PromptStore) watchLoop(watcher *fsnotify.Watcher) {
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for {
		select {
		case <-p.stop:
			return
		case _, ok := <-watcher.Events:
			if !ok {
				return
			}
			// 只关心写/创建/重命名/删除；防抖窗口内的连续事件合并为一次重载。
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(p.debounce)
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Printf("[prompt] WARN 热加载事件错误: %v", err)
		case <-timer.C:
			p.reload()
		}
	}
}

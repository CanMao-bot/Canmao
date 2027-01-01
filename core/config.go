package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	// 内嵌 IANA 时区库：服务器缺少 /usr/share/zoneinfo 时，
	// time.LoadLocation("Asia/Shanghai") 仍然可用，不依赖宿主机配置。
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Bot       BotConfig       `yaml:"bot"`
	QQBot     QQBotConfig     `yaml:"qqbot"`
	Data      DataConfig      `yaml:"data"`
	AI        AIConfig        `yaml:"ai"`
	Memory    MemoryConfig    `yaml:"memory"`
	Mood      MoodConfig      `yaml:"mood"`
	Persona   PersonaConfig   `yaml:"persona"`
	Web       WebConfig       `yaml:"web"`
	Sched     SchedConfig     `yaml:"sched"`
	Media     MediaConfig     `yaml:"media"`
	ACP       ACPConfig       `yaml:"acp"`
	MCP       MCPConfig       `yaml:"mcp"`
	Skills    SkillsConfig    `yaml:"skills"`
	Plugin    PluginConfig    `yaml:"plugin"`
	GroupReq  GroupReqConfig  `yaml:"group_request"`
	Features  FeaturesConfig  `yaml:"features"`
	Community CommunityConfig `yaml:"community"`
	Workspace WorkspaceConfig `yaml:"workspace"`
	Progress  ProgressConfig  `yaml:"progress"`
	Privilege PrivilegeConfig `yaml:"privilege"`
	DSHBridge DSHBridgeConfig `yaml:"dsh_bridge"`
}

// DSHBridgeConfig 控制 Canmao 对 DSH（DeepSeek Harness）的单向控制桥接。
// 开启后本机监听唤醒回调并提供 dsh_* 工具；只有主人/管理员能调用这些工具。
type DSHBridgeConfig struct {
	Enabled        *bool  `yaml:"enabled"`         // nil=开启；需要本机装有 dsh-canmao-bridge 插件
	ListenAddr     string `yaml:"listen_addr"`     // 唤醒回调监听地址，默认 127.0.0.1:39872
	DSHURL         string `yaml:"dsh_url"`         // DSH 桥接地址，默认 http://127.0.0.1:39871
	TokenFile      string `yaml:"token_file"`      // 共享令牌文件，默认 data.dir/dsh-bridge/token
	TimeoutSeconds int    `yaml:"timeout_seconds"` // 调用 DSH 的超时秒数，默认 20
}

// PrivilegeConfig 保留四项主人专属安全能力的显式开关。
// 全部默认 false: 群主/超管与主人同权, 但不自动获得凭据管理、免审批、
// 工作区外文件访问和极危审批权。只有主人明确改配置才会放开。
type PrivilegeConfig struct {
	OwnerProviderAdmin    bool `yaml:"owner_provider_admin"`    // /provider 增删改 API 密钥/端点
	OwnerExemptApproval   bool `yaml:"owner_exempt_approval"`   // 工具免人工审批
	OwnerFileAccess       bool `yaml:"owner_file_access"`       // 工作区外全盘文件访问
	OwnerCriticalApproval bool `yaml:"owner_critical_approval"` // RiskCritical 操作批准权
}

// ProgressConfig 控制长任务执行过程中的“正在干什么”播报。
// 播报复用同一条入站消息的 msg_id 与递增 msg_seq, 不另起会话。
type ProgressConfig struct {
	Enabled         *bool `yaml:"enabled"`            // nil=开启；false 时进度工具也不发送
	AfterSeconds    int   `yaml:"after_seconds"`      // 后台计时器兜底间隔(秒), 默认 8
	ThrottleSeconds int   `yaml:"throttle_seconds"`   // 两条普通播报的最小间隔(秒), 默认 8
	MaxPerTurn      int   `yaml:"max_per_turn"`       // 单 turn 播报硬上限, 默认 3
	GroupMaxPerTurn int   `yaml:"group_max_per_turn"` // 群聊普通播报上限, 默认 1；失败播报不受此限
}

type WorkspaceConfig struct {
	Enabled  *bool  `yaml:"enabled"` // 默认开启；每群共享一个持久工作区
	Dir      string `yaml:"dir"`     // 空值使用data.dir/workspaces
	RGBinary string `yaml:"rg_binary"`
}

type CommunityConfig struct {
	Enabled        *bool  `yaml:"enabled"` // nil enables deterministic community features
	Timezone       string `yaml:"timezone"`
	DefaultMode    string `yaml:"default_mode"`     // separate/global; private accounts remain isolated
	TransferFeeBPS int    `yaml:"transfer_fee_bps"` // 100 basis points = 1%
}

// FeaturesConfig 细粒度功能开关(*bool, nil=默认开启)
type FeaturesConfig struct {
	Quote        *bool `yaml:"quote"`          // 引用消息注入 + view_message 工具
	AtParse      *bool `yaml:"at_parse"`       // 收到的 [CQ:at] 解析为 [@昵称(QQ)]
	AtSend       *bool `yaml:"at_send"`        // 回复中 [@QQ号] 转为真实 at 段
	FileRecvHint *bool `yaml:"file_recv_hint"` // 收到文件时给 AI 追加 [收到文件] 提示
	SilentDeny   *bool `yaml:"silent_deny"`    // 群内无权限命令静默(关闭则回复"无权限")
	EnvInject    *bool `yaml:"env_inject"`     // 群上下文注入 [当前环境](群名/群号/时间)
	GroupMeta    *bool `yaml:"group_meta"`     // 群 meta(自己身份/头衔/管理名单) + get_member_info 工具
	MsgTimestamp *bool `yaml:"msg_timestamp"`  // 独立的历史消息时间索引
}

// FeatureOn 功能开关取值: nil 视为开启
func FeatureOn(p *bool) bool { return p == nil || *p }

// GroupReqConfig 入群申请管理配置
type GroupReqConfig struct {
	Enabled bool `yaml:"enabled"` // 入群申请管理开关(bot 是群管理时生效)
}

// ACPConfig 调用 opencode 等 ACP agent 干活
type ACPConfig struct {
	Enabled bool   `yaml:"enabled"`
	Binary  string `yaml:"binary"`  // opencode 二进制路径
	Cwd     string `yaml:"cwd"`     // 默认工作目录
	Tool    bool   `yaml:"tool"`    // 给 AI 提供 opencode_task 工具
	Timeout int    `yaml:"timeout"` // 单任务超时秒
}

// MediaConfig 图像生成/TTS 配置
type MediaConfig struct {
	Enabled     bool   `yaml:"enabled"`
	BaseURL     string `yaml:"base_url"` // DashScope API, 默认 https://dashscope.aliyuncs.com
	APIKey      string `yaml:"api_key"`
	ImageModel  string `yaml:"image_model"`  // 图像生成模型, 默认 wanx-v1
	TTSEndpoint string `yaml:"tts_endpoint"` // TTS 模型, 默认 qwen3-tts-flash
	Voice       string `yaml:"voice"`        // 默认音色
}

// SchedConfig 定时任务配置
type SchedConfig struct {
	Enabled      bool `yaml:"enabled"`
	ScheduleTool bool `yaml:"schedule_tool"` // 给 AI 定时任务工具
}

// WebConfig web 搜索/爬取/浏览器配置
type WebConfig struct {
	Enabled     bool   `yaml:"enabled"`
	Proxy       string `yaml:"proxy"`        // HTTP 代理(境内访问国外网站)
	BrowserPath string `yaml:"browser_path"` // playwright 脚本路径
	DesktopPath string `yaml:"desktop_path"` // 桌面截图脚本路径
	Python      string `yaml:"python"`       // Python 解释器路径，空值自动查找
}

// PersonaConfig 人设系统配置
type PersonaConfig struct {
	Enabled      bool   `yaml:"enabled"`       // 人设系统开关
	Base         string `yaml:"base"`          // 基础人设描述
	SelfImprove  bool   `yaml:"self_improve"`  // 自我优化开关
	ImproveEvery int    `yaml:"improve_every"` // 每N条消息反思一次
}

// MoodConfig 心情/主动回复配置
type MoodConfig struct {
	Enabled              bool `yaml:"enabled"`                    // 心情系统开关
	Proactive            bool `yaml:"proactive"`                  // 主动回复开关
	EveryN               int  `yaml:"every_n"`                    // 既有心情自主管理检查间隔，聊天插话不再按条数触发
	InterjectQuiet       int  `yaml:"interject_quiet_seconds"`    // 合并消息的安静窗口(默认6秒)
	InterjectMaxWait     int  `yaml:"interject_max_wait_seconds"` // 持续聊天最多合并20秒再评估
	InterjectTimeout     int  `yaml:"interject_timeout_seconds"`  // 单次判断和拟稿时限(默认45秒)
	InterjectHourlyLimit int  `yaml:"interject_hourly_limit"`     // 每群每小时最多插话次数(默认6)
	RememberTool         bool `yaml:"remember_tool"`              // 是否给 AI 主动记忆工具
	CooldownMin          int  `yaml:"cooldown_min_minutes"`       // 插话冷却最小分钟(默认5)
	CooldownMax          int  `yaml:"cooldown_max_minutes"`       // 插话冷却最大分钟(默认15, 实际取随机区间)
	CareCooldown         int  `yaml:"care_cooldown_minutes"`      // 情感关怀冷却分钟(默认2, 低落时更快再次安慰)
	PunishEnabled        bool `yaml:"punish_enabled"`             // 心情驱动自主管理操作开关(心情极差时禁言/改昵称惹怒者, 免审批)
	PunishMoodThreshold  int  `yaml:"punish_mood_threshold"`      // 自主惩罚心情阈值(默认30, 值低于此或 angry 时触发)
	PunishCooldownMin    int  `yaml:"punish_cooldown_minutes"`    // 自主惩罚间隔分钟(默认30, 防反复惩罚)
}

// MemoryConfig 记忆机制配置
type MemoryConfig struct {
	Enabled      bool   `yaml:"enabled"`
	EmbedBaseURL string `yaml:"embed_base_url"`
	EmbedAPIKey  string `yaml:"embed_api_key"`
	EmbedModel   string `yaml:"embed_model"`
	RecallLimit  int    `yaml:"recall_limit"`
	VisionModel  string `yaml:"vision_model"` // ai.image_mode=caption 时使用的图片转述模型
	// FilesDir 文件型记忆根目录（MEMORY.md/daily/digest/index）；空表示 <data.dir>/memory
	FilesDir string `yaml:"files_dir"`
	// 自动笔记：每 AutoInterval 轮对话在后台蒸馏一篇 daily 主题笔记。
	// AutoEnabled nil 视为开启；AutoModel 留空时退回当前默认模型（建议填小模型）。
	AutoEnabled  *bool  `yaml:"auto_enabled"`
	AutoInterval int    `yaml:"auto_interval"`
	AutoModel    string `yaml:"auto_model"`
}

type BotConfig struct {
	Name         string   `yaml:"name"`
	MasterID     string   `yaml:"master_id"`
	Prefix       string   `yaml:"prefix"`
	AdminIDs     []string `yaml:"admin_ids"`
	TimezoneName string   `yaml:"timezone_name"` // IANA 时区；空值默认 Asia/Shanghai
}

// BotLocation 返回 bot.timezone_name 对应的时区。
// 空值按 Asia/Shanghai 处理；非法名称返回错误，由 LoadConfig 在启动时拦截。
func (c *Config) BotLocation() (*time.Location, error) {
	name := ""
	if c != nil {
		name = strings.TrimSpace(c.Bot.TimezoneName)
	}
	if name == "" {
		name = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("bot.timezone_name %q 无效: %w", name, err)
	}
	return loc, nil
}

// QQBotConfig QQ 官方机器人开放平台的接入凭据
type QQBotConfig struct {
	AppID   string `yaml:"app_id"`  // 机器人 AppID
	Secret  string `yaml:"secret"`  // 机器人 AppSecret
	Sandbox bool   `yaml:"sandbox"` // 使用平台沙箱环境
	// FullGroupMsg 是实验开关: true 时 identify 额外声明 1<<31。默认 false。
	// 2026-12-10 真机实测: 未授权时声明这一位会被平台以 4009(会话无效)拒绝,
	// bot 陷入退避起不来; 未 @ 的群消息实际靠管理端「接收所有消息」+ 1<<25。
	FullGroupMsg *bool `yaml:"full_group_msg"`
}

type DataConfig struct {
	Dir               string `yaml:"dir"`
	FileRetentionDays int    `yaml:"file_retention_days"` // 缓存文件保留天数, 0=不清理
}

type AIConfig struct {
	BaseURL          string   `yaml:"base_url"`
	APIKey           string   `yaml:"api_key"`
	Model            string   `yaml:"model"`
	ReasoningEffort  string   `yaml:"reasoning_effort"` // 按提供商协议传递；空值不发送
	ThinkingEnabled  *bool    `yaml:"thinking_enabled"` // nil省略；兼容thinking.type=enabled/disabled
	CommandReview    string   `yaml:"command_review"`   // manual=人工审批 / ai=独立模型审核命令
	ImageMode        string   `yaml:"image_mode"`       // native=原图交给当前模型 / caption=独立模型转述
	SystemPrompt     string   `yaml:"system_prompt"`
	MaxTokens        int      `yaml:"max_tokens"`
	Temperature      float64  `yaml:"temperature"`
	Timeout          int      `yaml:"timeout"`
	DefaultOn        bool     `yaml:"default_on"`
	MaxHistory       int      `yaml:"max_history"`
	CompactToken     int      `yaml:"compact_token"`
	SessionMode      string   `yaml:"session_mode"`      // group: merged=全群合并 / separate=按用户独立
	MentionOnly      bool     `yaml:"mention_only"`      // 群内仅 @bot 时响应
	ReplyProbability *float64 `yaml:"reply_probability"` // 群消息概率触发 AI(0~1, 0=禁用), nil=默认全触发
	// Deprecated: B21 起不再参与上下文窗口解析。旧配置里的 context_window 曾把
	// 所有未收录模型伪装成同一个值(默认 64000)，现已由 default_context_window
	// 取代；仅保留字段以兼容旧文件，不再读取。
	ContextWindow int `yaml:"context_window"`
	// DefaultContextWindow 是未收录模型的上下文窗口默认值(来源标注为“默认”)。
	// 主人 2026-12-12 告知：现在新模型一律 1M 上下文。
	DefaultContextWindow int `yaml:"default_context_window"`
	// ModelsDev 控制 models.dev 模型元数据目录的拉取与缓存。
	ModelsDev           ModelsDevConfig  `yaml:"models_dev"`
	MaxIterations       int              `yaml:"max_iterations"`        // Agent 工具调用最大轮数
	ToolResultMax       int              `yaml:"tool_result_max"`       // 工具结果最大字符数(超出截断)
	ModeDefault         string           `yaml:"mode_default"`          // 默认会话模式: work|code
	ModeLocked          ModeLockedGroups `yaml:"mode_locked"`           // 这些群不许切换模式
	PromptDir           string           `yaml:"prompt_dir"`            // 提示词目录, 空值用 prompts
	ReportFileThreshold int              `yaml:"report_file_threshold"` // 最终回复超过该字符数写成文件附件；0=默认 500
	ReportFileExt       string           `yaml:"report_file_ext"`       // 报告扩展名 md|txt，默认 md
	UsageMaxRows        int64            `yaml:"usage_max_rows"`        // 0 默认不清理，正数限制 usage 条数
	UsageQueueSize      int              `yaml:"usage_queue_size"`      // 0 默认 256，队满丢弃并计数
	// 正常 @ 回复时注入的群聊背景：N 条 / 时间窗。注入块只存在于本次请求，
	// 排在历史消息之后，不写会话库。0 表示用默认值(15 条 / 30 分钟)。
	GroupContextLimit         int `yaml:"group_context_limit"`
	GroupContextWindowMinutes int `yaml:"group_context_window_minutes"`
	// ToolTimeout 是单个工具调用的默认硬超时（秒）。B22 之前 run_command 只有
	// 执行器兜底的 2 分钟，真机出现过 elapsed_ms=67914 的挂起记录。0=默认 120。
	ToolTimeout int `yaml:"tool_timeout"`
	// ToolBackgroundSeconds 是“长工具自动转后台”的阈值（秒）。B24 起
	// run_command 超过该值立刻返回句柄，结果稍后回投会话。0=默认 20，
	// 负数=关闭自动后台化（短命令永远是同步返回，不受此项影响）。
	ToolBackgroundSeconds int `yaml:"tool_background_seconds"`
	// ToolBackgroundMax 是同时运行的后台工具上限。槽位满时该次调用继续
	// 同步等待，不排队、不无界增长。0=默认 4。
	ToolBackgroundMax int `yaml:"tool_background_max"`
	// SubagentRetryAttempts 是子代理单次模型调用失败后的重试次数（不含首次）。
	// 429 / 5xx / 网络 / 空正文走这一层；取消与超时（任务级）不重试。0=默认 2。
	SubagentRetryAttempts int `yaml:"subagent_retry_attempts"`
	// SubagentRetryBaseMS 是重试退避基数（毫秒）。429 用更长的固定倍数，
	// 5xx/网络/空正文用指数退避。0=默认 800。
	SubagentRetryBaseMS int `yaml:"subagent_retry_base_ms"`
	// SubagentDedupTTL 是"同一 scope 同一 task/goal"的重复派发去重窗口（秒）。
	// 窗口内重复 spawn 直接返回已有 task_id。0=默认 600。
	SubagentDedupTTL int `yaml:"subagent_dedup_ttl"`
	// SubagentDedupKey 是去重键策略（B23）：task（默认，scope+task+goal）/
	// strict（再包含 workdir 与 task_mode）/ off（关闭去重）。未知值按 task。
	SubagentDedupKey string `yaml:"subagent_dedup_key"`
}

// ModelsDevConfig 控制 models.dev 元数据目录。目录只用于补齐
// “上下文窗口 / 输出上限 / 是否对话模型 / 公开牌价”，解析失败一律降级到
// 内置表与默认值，绝不影响启动。
type ModelsDevConfig struct {
	Enabled *bool `yaml:"enabled"` // nil=开启；false 时完全不联网
	// URL 允许指向镜像；默认 https://models.dev/api.json
	URL string `yaml:"url"`
	// Proxy 是显式代理(如 http://127.0.0.1:7890)。空=直连。
	// 🔴 刻意不读 HTTP_PROXY/HTTPS_PROXY：本机那两个变量指向已失效端口。
	Proxy string `yaml:"proxy"`
	// TimeoutSeconds 单次拉取硬超时，默认 20 秒。
	TimeoutSeconds int `yaml:"timeout_seconds"`
	// RefreshHours 定时刷新间隔，默认 24 小时。
	RefreshHours int `yaml:"refresh_hours"`
	// Dir 是缓存目录；空值用 data.dir/modelsdev。
	Dir string `yaml:"dir"`
	// Providers 把本地 provider 名映射到 models.dev 的 provider key，
	// 例如 token-plan: alibaba-token-plan。未列出的名字先按同名匹配，再全局查找。
	Providers map[string]string `yaml:"providers"`
}

// ModeLockedGroups 支持 YAML 列表或逗号/空格分隔的字符串。
type ModeLockedGroups []string

func (m *ModeLockedGroups) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return err
		}
		*m = normalizeGroupIDs(list)
		return nil
	case yaml.ScalarNode:
		var raw string
		if err := node.Decode(&raw); err != nil {
			return err
		}
		*m = normalizeGroupIDs(strings.Fields(strings.NewReplacer(",", " ", ";", " ").Replace(raw)))
		return nil
	default:
		return fmt.Errorf("ai.mode_locked 须为群标识列表或逗号分隔的字符串")
	}
}

func normalizeGroupIDs(list []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, id := range list {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

type MCPConfig struct {
	Servers []MCPServer `yaml:"servers"`
}

type MCPServer struct {
	Name      string   `yaml:"name"`
	Transport string   `yaml:"transport"`
	Command   string   `yaml:"command"`
	Args      []string `yaml:"args"`
	Env       []string `yaml:"env"`
	Enabled   bool     `yaml:"enabled"`
}

type SkillsConfig struct {
	Dir            string `yaml:"dir"`             // 随程序提供的只读技能目录
	LearnedDir     string `yaml:"learned_dir"`     // AI 自建与云仓库安装技能目录；空=data.dir/skills
	RegistryURL    string `yaml:"registry_url"`    // 云技能仓库，默认 https://clawhub.ai
	Proxy          string `yaml:"proxy"`           // 访问云仓库的代理，空=直连
	TimeoutSeconds int    `yaml:"timeout_seconds"` // 云仓库请求超时秒数，默认 30
}

type PluginConfig struct {
	Dir string `yaml:"dir"`
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件 %s: %w", path, err)
	}
	cfg := &Config{}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("解析配置文件 %s: %w", path, err)
	}
	cfg.applyDefaults()
	if _, err := cfg.BotLocation(); err != nil {
		return nil, err
	}
	if cfg.AI.ImageMode != "native" && cfg.AI.ImageMode != "caption" {
		return nil, fmt.Errorf("ai.image_mode 须为 native 或 caption")
	}
	if cfg.AI.CommandReview != "manual" && cfg.AI.CommandReview != "ai" {
		return nil, fmt.Errorf("ai.command_review 须为 manual 或 ai")
	}
	if cfg.AI.ModeDefault != "work" && cfg.AI.ModeDefault != "code" {
		return nil, fmt.Errorf("ai.mode_default 须为 work 或 code")
	}
	if cfg.AI.UsageMaxRows < 0 || cfg.AI.UsageQueueSize < 0 {
		return nil, fmt.Errorf("ai.usage_max_rows / usage_queue_size 须为非负数")
	}
	abs, err := filepath.Abs(path)
	if err == nil {
		cfg.Data.Dir = absDir(filepath.Dir(abs), cfg.Data.Dir)
		cfg.Skills.Dir = absDir(filepath.Dir(abs), cfg.Skills.Dir)
		cfg.Skills.LearnedDir = absDir(filepath.Dir(abs), cfg.Skills.LearnedDir)
		cfg.Plugin.Dir = absDir(filepath.Dir(abs), cfg.Plugin.Dir)
		cfg.AI.PromptDir = absDir(filepath.Dir(abs), cfg.AI.PromptDir)
		if cfg.AI.ModelsDev.Dir != "" {
			cfg.AI.ModelsDev.Dir = absDir(filepath.Dir(abs), cfg.AI.ModelsDev.Dir)
		}
		if cfg.Workspace.Dir != "" {
			cfg.Workspace.Dir = absDir(filepath.Dir(abs), cfg.Workspace.Dir)
		}
		if cfg.Memory.FilesDir != "" {
			cfg.Memory.FilesDir = absDir(filepath.Dir(abs), cfg.Memory.FilesDir)
		}
	}
	return cfg, nil
}

func (c *Config) applyDefaults() {
	if c.AI.CommandReview == "" {
		c.AI.CommandReview = "manual"
	}
	if c.AI.ImageMode == "" {
		c.AI.ImageMode = "native"
	}
	if c.Community.Timezone == "" {
		c.Community.Timezone = "Asia/Shanghai"
	}
	if c.Community.DefaultMode != "global" {
		c.Community.DefaultMode = "separate"
	}
	if c.Community.TransferFeeBPS < 0 {
		c.Community.TransferFeeBPS = 0
	}
	if c.Community.TransferFeeBPS > 1000 {
		c.Community.TransferFeeBPS = 1000
	}
	if c.Bot.Name == "" {
		c.Bot.Name = "罐头喵"
	}
	if strings.TrimSpace(c.Bot.TimezoneName) == "" {
		c.Bot.TimezoneName = "Asia/Shanghai"
	}
	if c.Bot.Prefix == "" {
		c.Bot.Prefix = "/"
	}
	if c.Data.Dir == "" {
		c.Data.Dir = "data"
	}
	if c.AI.MaxTokens <= 0 {
		c.AI.MaxTokens = 4096
	}
	if c.AI.Temperature == 0 {
		c.AI.Temperature = 0.7
	}
	if c.AI.Timeout <= 0 {
		c.AI.Timeout = 120
	}
	if c.AI.MaxHistory <= 0 {
		c.AI.MaxHistory = 200
	}
	if c.AI.SessionMode == "" {
		c.AI.SessionMode = "merged"
	}
	if c.AI.ModeDefault == "" {
		c.AI.ModeDefault = "work"
	}
	if c.AI.PromptDir == "" {
		c.AI.PromptDir = "prompts"
	}
	if c.AI.ReportFileThreshold <= 0 {
		c.AI.ReportFileThreshold = 500
	}
	c.AI.ReportFileExt = strings.ToLower(strings.TrimSpace(c.AI.ReportFileExt))
	if c.AI.ReportFileExt != "txt" {
		c.AI.ReportFileExt = "md"
	}
	if c.Progress.AfterSeconds <= 0 {
		c.Progress.AfterSeconds = 8
	}
	if c.Progress.ThrottleSeconds <= 0 {
		c.Progress.ThrottleSeconds = 8
	}
	if c.Progress.MaxPerTurn <= 0 {
		c.Progress.MaxPerTurn = 3
	}
	if c.Progress.GroupMaxPerTurn <= 0 {
		c.Progress.GroupMaxPerTurn = 1
	}
	if c.Progress.GroupMaxPerTurn > c.Progress.MaxPerTurn {
		c.Progress.GroupMaxPerTurn = c.Progress.MaxPerTurn
	}
	if c.AI.ReplyProbability == nil {
		v := 1.0 // 默认全触发
		c.AI.ReplyProbability = &v
	} else if *c.AI.ReplyProbability < 0 {
		*c.AI.ReplyProbability = 0
	} else if *c.AI.ReplyProbability > 1 {
		*c.AI.ReplyProbability = 1.0
	}
	if c.AI.MaxIterations <= 0 {
		c.AI.MaxIterations = 500
	}
	if c.AI.ToolResultMax <= 0 {
		c.AI.ToolResultMax = 3000
	}
	if c.AI.ToolTimeout <= 0 {
		c.AI.ToolTimeout = 120
	}
	if c.AI.ToolBackgroundMax <= 0 {
		c.AI.ToolBackgroundMax = 4
	}
	// 0 表示默认 20 秒；负数保留原值表示关闭。applyDefaults 不把负数改成默认。
	if c.AI.ToolBackgroundSeconds == 0 {
		c.AI.ToolBackgroundSeconds = 20
	}
	if c.AI.SubagentRetryAttempts <= 0 {
		c.AI.SubagentRetryAttempts = 2
	}
	if c.AI.SubagentRetryBaseMS <= 0 {
		c.AI.SubagentRetryBaseMS = 800
	}
	if c.AI.SubagentDedupTTL <= 0 {
		c.AI.SubagentDedupTTL = 600
	}
	switch c.AI.SubagentDedupKey {
	case "strict", "off":
	default:
		// 空值与写错的值一律回到默认 task：不能在配置写错时悄悄关掉去重。
		c.AI.SubagentDedupKey = "task"
	}
	// ai.context_window 已废弃(B21)：不再把未收录模型统一伪装成 64000。
	// 未收录模型改用 default_context_window，来源显示为“默认”。
	if c.AI.DefaultContextWindow <= 0 {
		c.AI.DefaultContextWindow = 1048576
	}
	md := &c.AI.ModelsDev
	if md.Enabled == nil {
		on := true
		md.Enabled = &on
	}
	if md.URL == "" {
		md.URL = "https://models.dev/api.json"
	}
	if md.TimeoutSeconds <= 0 {
		md.TimeoutSeconds = 20
	}
	if md.RefreshHours <= 0 {
		md.RefreshHours = 24
	}
	if c.Skills.Dir == "" {
		c.Skills.Dir = "skills"
	}
	if c.Skills.LearnedDir == "" {
		c.Skills.LearnedDir = filepath.Join(c.Data.Dir, "skills")
	}
	if c.Skills.RegistryURL == "" {
		c.Skills.RegistryURL = "https://clawhub.ai"
	}
	if c.Skills.TimeoutSeconds <= 0 {
		c.Skills.TimeoutSeconds = 30
	}
	if c.Plugin.Dir == "" {
		c.Plugin.Dir = "plugins"
	}
	if c.Memory.RecallLimit <= 0 {
		c.Memory.RecallLimit = 5
	}
	if c.Memory.EmbedModel == "" {
		c.Memory.EmbedModel = "text-embedding-v4"
	}
	if c.Memory.AutoEnabled == nil {
		on := true // 自动笔记默认开启；memory.enabled=false 时整体不生效
		c.Memory.AutoEnabled = &on
	}
	if c.Memory.AutoInterval <= 0 {
		c.Memory.AutoInterval = 5
	}
	if c.Media.BaseURL == "" {
		c.Media.BaseURL = "https://dashscope.aliyuncs.com"
	}
	if c.Media.ImageModel == "" {
		c.Media.ImageModel = "qwen-image-2.0"
	}
	if c.Media.TTSEndpoint == "" {
		c.Media.TTSEndpoint = "qwen3-tts-flash"
	}
	if c.ACP.Timeout <= 0 {
		c.ACP.Timeout = 300
	}
	if c.Mood.EveryN <= 0 {
		c.Mood.EveryN = 15
	}
	if c.Mood.CooldownMin <= 0 {
		c.Mood.CooldownMin = 5
	}
	if c.Mood.CooldownMax < c.Mood.CooldownMin {
		c.Mood.CooldownMax = c.Mood.CooldownMin
	}
	if c.Mood.CooldownMax <= 0 {
		c.Mood.CooldownMax = 15
	}
	if c.Mood.CareCooldown <= 0 {
		c.Mood.CareCooldown = 2
	}
	if c.Mood.PunishMoodThreshold <= 0 {
		c.Mood.PunishMoodThreshold = 30
	}
	if c.Mood.PunishCooldownMin <= 0 {
		c.Mood.PunishCooldownMin = 30
	}
	if c.Persona.ImproveEvery <= 0 {
		c.Persona.ImproveEvery = 20
	}
}

func absDir(base, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}

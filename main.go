package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"gobot/adapter"
	"gobot/core"
	"gobot/services/acp"
	"gobot/services/ai"
	"gobot/services/autonote"
	"gobot/services/community"
	"gobot/services/dashscope"
	"gobot/services/dshbridge"
	"gobot/services/file"
	"gobot/services/groupreq"
	"gobot/services/hooks"
	"gobot/services/mcp"
	"gobot/services/memory"
	"gobot/services/plugin"
	"gobot/services/sched"
	"gobot/services/shell"
	"gobot/services/skill"
	"gobot/services/web"
	"gobot/services/workspace"
	"gobot/store/allow"
	communitystore "gobot/store/community"
	"gobot/store/group"
	hookstore "gobot/store/hooks"
	memfile "gobot/store/memfile"
	memstore "gobot/store/memory"
	"gobot/store/modelwin"
	moodstore "gobot/store/mood"
	"gobot/store/notewm"
	"gobot/store/perm"
	personastore "gobot/store/persona"
	"gobot/store/provider"
	schedstore "gobot/store/sched"
	"gobot/store/session"
	"gobot/store/usage"
	workspacestore "gobot/store/workspace"
)

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg, err := core.LoadConfig("config.yaml")
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	// 存储层
	permStore, err := perm.New(cfg.Data.Dir)
	if err != nil {
		log.Fatalf("初始化权限存储失败: %v", err)
	}
	defer permStore.Close()

	sessStore, err := session.New(cfg.Data.Dir)
	if err != nil {
		log.Fatalf("初始化会话存储失败: %v", err)
	}
	defer sessStore.Close()

	allowStore, err := allow.New(cfg.Data.Dir)
	if err != nil {
		log.Fatalf("初始化免审批存储失败: %v", err)
	}
	defer allowStore.Close()

	// 核心 + 适配层(QQ 官方机器人开放平台)
	bot := core.NewBot(cfg)
	qq, err := adapter.New(adapter.Config{
		AppID:        cfg.QQBot.AppID,
		Secret:       cfg.QQBot.Secret,
		Sandbox:      cfg.QQBot.Sandbox,
		FullGroupMsg: cfg.QQBot.FullGroupMsg,
	})
	if err != nil {
		log.Fatalf("QQ 机器人配置无效: %v", err)
	}
	if err := qq.Verify(); err != nil {
		log.Fatalf("连接 QQ 官方平台失败: %v", err)
	}
	bot.SetSender(qq)

	// 事件分发
	qq.SetEventHandler(func(ev *core.Event) {
		if ev == nil {
			return
		}
		// Private commands may contain provider credentials; never log message bodies
		// or account identifiers.
		log.Printf("[event] type=%s detail=%s notice=%s request=%s", ev.Type, ev.DetailType, ev.NoticeType, ev.RequestType)
		bot.Dispatch(ev)
	})
	// 事件连接在后台维持, 中断后由适配层自动重连。
	go func() {
		if err := qq.Start(ctx); err != nil {
			log.Printf("[adapter] 事件连接停止: %v", err)
		}
	}()

	// 加载 Skills：bundled 只读 + learned/cloud 可写；技能内容每轮从管理器实时读取。
	skillRegistry := skill.NewRegistry(skill.RegistryConfig{
		BaseURL: cfg.Skills.RegistryURL,
		Proxy:   cfg.Skills.Proxy,
		Timeout: time.Duration(cfg.Skills.TimeoutSeconds) * time.Second,
	})
	skillMgr, err := skill.NewManager(cfg.Skills.Dir, cfg.Skills.LearnedDir, skillRegistry)
	if err != nil {
		log.Fatalf("加载 Skills 失败: %v", err)
	}
	log.Printf("[skill] 加载 %d 个 skills (bundled=%s, learned=%s, registry=%s)",
		len(skillMgr.List()), cfg.Skills.Dir, cfg.Skills.LearnedDir, cfg.Skills.RegistryURL)

	// AI 服务
	aiSvc := ai.New(cfg, permStore, sessStore, allowStore, bot)
	// B24b：上一进程遗留的“运行中”后台工具在这里判失败并留痕。后台任务是
	// 进程内 goroutine，重启后不会复活；不处置就会永远停在 background。
	aiSvc.RecoverBackgroundTools()
	usageStore, err := usage.New(cfg.Data.Dir, usage.Options{MaxRows: cfg.AI.UsageMaxRows})
	if err != nil {
		log.Fatalf("初始化用量存储失败: %v", err)
	}
	defer usageStore.Close()
	if err := aiSvc.SetUsageStore(usageStore); err != nil {
		log.Fatalf("初始化用量采集失败: %v", err)
	}
	defer aiSvc.CloseUsage()
	if !bot.GoBackground(aiSvc.RunUsage) {
		log.Printf("[usage] 聚合刷新未启动")
	}
	// 内部子代理：长任务挪出主 turn，主会话立即返回。调度循环挂进进程生命周期，
	// 停机时取消在途任务并 drain 队列。
	if bot.GoBackground(aiSvc.RunSubagents) {
		if limits, ok := aiSvc.SubagentLimits(); ok {
			nested := "关闭"
			if limits.MaxDepth > 0 {
				nested = fmt.Sprintf("开启(最多 %d 层)", limits.MaxDepth)
			}
			// 如实打印生效值：并发/全局/深度/超时/token 预算都来自调度器配置，
			// 不再写死一行可能与配置不符的字符串。
			log.Printf("[subagent] 内部子代理已启用 (同会话并发 %d, 构建类全局 %d, 队列 %d, 默认超时 %s, 嵌套 %s, goal 轮次上限 %d, goal token 预算 %d, 重复派发去重窗口 %s, 去重键策略 %s)",
				limits.MaxPerSession, limits.MaxBuildGlobal, limits.QueueSize, limits.DefaultTimeout, nested, limits.GoalIterations, limits.GoalTokens, limits.DedupTTL, limits.DedupKeyMode)
		} else {
			log.Printf("[subagent] 内部子代理调度器未初始化")
		}
	}
	// 完成钩子：任务终态先落库，再由合并窗口决定是否给父会话跑一轮。
	// 目标只来自任务记录里的父会话；权限仍由 AI 层的 authority 判定。
	hooksStore, err := hookstore.New(filepath.Join(cfg.Data.Dir, "hooks"), hookstore.Options{MaxRows: 10000})
	if err != nil {
		log.Fatalf("初始化钩子存储失败: %v", err)
	}
	defer hooksStore.Close()
	hooksSvc := hooks.New(hooksStore, aiSvc, hooks.ValidatorFunc(func(parent int64, scope, gid, uid string) error {
		se, err := sessStore.Get(parent)
		if err != nil {
			return err
		}
		if se == nil {
			return fmt.Errorf("父会话不存在")
		}
		if se.Scope != scope {
			return fmt.Errorf("父会话作用域不匹配")
		}
		if scope == "group" && se.GroupID != gid {
			return fmt.Errorf("父会话群标识不匹配")
		}
		if scope == "private" && uid != "" && se.UserID != "" && se.UserID != uid {
			return fmt.Errorf("父会话用户不匹配")
		}
		return nil
	}), hooks.Config{
		QueueLimit:       64,
		DropOnGroupError: true,
		GroupAlive: func(gid string) (bool, error) {
			getter, ok := bot.Sender.(core.GroupInfoGetter)
			if !ok {
				return true, nil
			}
			if _, err := getter.GetGroupInfo(gid); err != nil {
				// 无法区分“群解散”和“网络抖动”，交给 DropOnGroupError 决定。
				return false, err
			}
			return true, nil
		},
	})
	aiSvc.SetHookService(hooksSvc)
	if bot.GoBackground(hooksSvc.Run) {
		log.Printf("[hook] 完成钩子已启用 (合并窗口 2s, 每会话每小时 6 轮, 队列 64)")
	} else {
		log.Printf("[hook] 完成钩子未启动")
	}
	// DSH 桥接：Canmao 单向控制 DSH 会话（模型/思考强度/团队协作/权限范围），
	// DSH 任务轮次结束可回调唤醒 Canmao；工具仅主人/管理员可用。
	if core.FeatureOn(cfg.DSHBridge.Enabled) {
		bridge, berr := dshbridge.New(dshbridge.Options{
			ListenAddr: cfg.DSHBridge.ListenAddr,
			DSHURL:     cfg.DSHBridge.DSHURL,
			TokenFile:  cfg.DSHBridge.TokenFile,
			Timeout:    time.Duration(cfg.DSHBridge.TimeoutSeconds) * time.Second,
			DataDir:    cfg.Data.Dir,
			Bot:        bot,
			Perm:       permStore,
			Sessions:   sessStore,
			Runner:     aiSvc,
		})
		if berr != nil {
			log.Printf("[dshbridge] 初始化失败: %v", berr)
		} else {
			bridgeTools := bridge.Tools()
			for _, t := range bridgeTools {
				aiSvc.AddTool(t)
			}
			if serr := bridge.Start(); serr != nil {
				log.Printf("[dshbridge] 唤醒回调监听失败: %v", serr)
			} else {
				log.Printf("[dshbridge] 已启用：控制 %s，唤醒回调 %s，工具 %d 个（仅主人/管理员可用）",
					bridge.DSHURL(), bridge.Addr(), len(bridgeTools))
			}
			defer bridge.Close()
		}
	}
	var workspaces *workspacestore.Store
	if core.FeatureOn(cfg.Workspace.Enabled) {
		dir := cfg.Workspace.Dir
		if dir == "" {
			dir = filepath.Join(cfg.Data.Dir, "workspaces")
		}
		workspaces, err = workspacestore.New(dir)
		if err != nil {
			log.Fatalf("初始化工作区失败: %v", err)
		}
		defer workspaces.Close()
		aiSvc.SetWorkspaces(workspaces)
		for _, tool := range workspace.New(workspaces, cfg.Workspace.RGBinary, cfg.AI.ToolResultMax).Tools() {
			aiSvc.AddTool(tool)
		}
		log.Printf("[workspace] 工作区已启用（每群独立、私聊按用户隔离）")
	}
	// Provider 持久化存储
	provStore, err := provider.New(cfg.Data.Dir)
	if err != nil {
		log.Fatalf("初始化 provider 存储失败: %v", err)
	}
	aiSvc.SetProviderStore(provStore)
	if cfg.AI.ContextWindow > 0 {
		// 旧字段不再参与解析：它曾把所有未收录模型伪装成同一个值。
		log.Printf("[ai] ai.context_window=%d 已废弃，未收录模型改用 ai.default_context_window=%d",
			cfg.AI.ContextWindow, cfg.AI.DefaultContextWindow)
	}
	// 手动 per-model 窗口覆盖(/model ctx)的持久化；文件缺失不影响启动。
	if winStore, err := modelwin.New(cfg.Data.Dir); err != nil {
		log.Printf("[ai] 手动窗口覆盖存储初始化失败: %v", err)
	} else {
		aiSvc.ModelRegistry().SetWindowStore(winStore)
	}
	// models.dev 元数据：后台加载缓存并定时刷新，绝不阻塞启动。
	// 代理只来自 ai.models_dev.proxy，不读 HTTP_PROXY/HTTPS_PROXY。
	aiSvc.ModelRegistry().StartCatalog(ctx, cfg.AI.ModelsDev, cfg.Data.Dir)
	if err := aiSvc.ModelRegistry().InitFromConfig(); err != nil {
		log.Printf("[ai] 导入默认 provider 失败: %v", err)
	}
	// 用户组模型覆盖存储
	groupStore, err := group.New(cfg.Data.Dir)
	if err == nil {
		aiSvc.ModelRegistry().SetGroupStore(groupStore)
	}
	// 记忆机制
	if cfg.Memory.Enabled {
		memStore, err := memstore.New(cfg.Data.Dir)
		if err != nil {
			log.Printf("[memory] 初始化记忆存储失败: %v", err)
		} else {
			defer memStore.Close()
			embedder := memory.NewEmbedder(memory.EmbeddingConfig{
				BaseURL: cfg.Memory.EmbedBaseURL,
				APIKey:  cfg.Memory.EmbedAPIKey,
				Model:   cfg.Memory.EmbedModel,
			})
			mode := "混合检索"
			if !embedder.Configured() {
				embedder = nil
				mode = "本地中文检索"
			}
			memMgr := memory.New(memStore, embedder, cfg)
			aiSvc.SetMemoryManager(memMgr)
			log.Printf("[memory] 记忆机制已启用 (%s，按用户与会话隔离)", mode)

			// 文件型记忆层：人可读、可 git diff，布局对齐 QwenPaw。
			filesDir := cfg.Memory.FilesDir
			if filesDir == "" {
				filesDir = filepath.Join(cfg.Data.Dir, "memory")
			}
			if memFS, ferr := memfile.New(filesDir); ferr != nil {
				log.Printf("[memory] 文件记忆层初始化失败: %v", ferr)
			} else if lerr := memFS.EnsureLayout(); lerr != nil {
				log.Printf("[memory] 文件记忆层布局失败: %v", lerr)
			} else {
				var vectorizer memfile.Vectorizer
				if embedder != nil {
					vectorizer = memory.NewEmbedderVectorizer(embedder)
				}
				memFS.SetSearcher(memfile.NewHybridSearcher(memFS, vectorizer))
				log.Printf("[memory] 文件记忆层已就绪: %s", memFS.Root())

				// 自动笔记：每个作用域一个独立 memfile 根，后台 worker 消费有界队列。
				// 水位落在 data.dir，重启后从上次处理的位置继续。
				noteSvc := autonote.New(autonote.Config{
					Enabled:    cfg.Memory.AutoEnabled == nil || *cfg.Memory.AutoEnabled,
					Interval:   cfg.Memory.AutoInterval,
					Root:       filepath.Join(filesDir, "scopes"),
					Vectorizer: vectorizer,
				})
				if wm, werr := notewm.New(cfg.Data.Dir); werr != nil {
					log.Printf("[memory] 笔记水位存储初始化失败，本次运行使用进程内水位: %v", werr)
				} else {
					noteSvc.SetWatermarks(wm)
				}
				aiSvc.SetNotes(noteSvc)
				if noteSvc.Enabled() {
					label := cfg.Memory.AutoModel
					if label == "" {
						label = "默认模型"
					}
					if bot.GoBackground(noteSvc.Run) {
						log.Printf("[memory] 自动笔记已启用 (interval=%d 轮, model=%s)", noteSvc.Interval(), label)
					}
				} else {
					log.Printf("[memory] 自动笔记已关闭（/笔记 仍可手动触发）")
				}
			}
		}
	}
	// 心情系统
	if cfg.Mood.Enabled {
		moodStore, err := moodstore.New(cfg.Data.Dir)
		if err != nil {
			log.Printf("[mood] 初始化心情存储失败: %v", err)
		} else {
			moodMgr := ai.NewMoodManager(moodStore, bot, cfg.Mood.EveryN)
			moodMgr.SetPunish(
				cfg.Mood.PunishEnabled,
				cfg.Mood.PunishMoodThreshold,
				time.Duration(cfg.Mood.PunishCooldownMin)*time.Minute,
			)
			aiSvc.SetMoodManager(moodMgr)
			log.Printf("[mood] 心情系统已启用 (proactive=%v, cooldown=%d-%dmin, care=%dmin, punish=%v/%dmin)",
				cfg.Mood.Proactive, cfg.Mood.CooldownMin, cfg.Mood.CooldownMax, cfg.Mood.CareCooldown,
				cfg.Mood.PunishEnabled, cfg.Mood.PunishCooldownMin)
		}
	}
	// 人设系统
	if cfg.Persona.Enabled {
		personaStore, err := personastore.New(cfg.Data.Dir)
		if err != nil {
			log.Printf("[persona] 初始化人设存储失败: %v", err)
		} else {
			pm := ai.NewPersonaManager(personaStore, bot, cfg)
			if cfg.Persona.Base != "" {
				pm.SetBase(cfg.Persona.Base)
			}
			aiSvc.SetPersonaManager(pm)
			log.Printf("[persona] 人设系统已启用 (selfImprove=%v, everyN=%d)", cfg.Persona.SelfImprove, cfg.Persona.ImproveEvery)
		}
	}
	// Web 搜索/爬取/浏览器
	if cfg.Web.Enabled {
		webSvc := web.New(web.Config{
			Proxy:   cfg.Web.Proxy,
			Timeout: 30,
			Python:  cfg.Web.Python,
		})
		webSvc.SetImageHandler(aiSvc.SaveToolImage)
		aiSvc.AddTool(webSvc.NewSearchTool())
		aiSvc.AddTool(webSvc.NewFetchTool())
		browserPath := cfg.Web.BrowserPath
		if browserPath == "" {
			browserPath = filepath.Join(cwd(), "scripts/browser.py")
		}
		desktopPath := cfg.Web.DesktopPath
		if desktopPath == "" {
			desktopPath = filepath.Join(cwd(), "scripts/desktop.py")
		}
		aiSvc.AddTool(webSvc.NewBrowserTool(browserPath))
		aiSvc.AddTool(webSvc.NewDesktopScreenshotTool(desktopPath))
		log.Printf("[web] Web 与截图能力已启用 (search/fetch/browser/desktop_screenshot)")
	}

	// Community policy precedes file/plugin/AI services and their control paths.
	var communitySvc *community.Service
	if core.FeatureOn(cfg.Community.Enabled) {
		communityStore, err := communitystore.New(cfg.Data.Dir)
		if err != nil {
			log.Fatalf("初始化群娱存储失败: %v", err)
		}
		defer communityStore.Close()
		communitySvc, err = community.New(bot, communityStore, permStore)
		if err != nil {
			log.Fatalf("初始化群娱服务失败: %v", err)
		}
		bot.RegisterService(communitySvc)
	}

	// 定时任务服务
	var schedSvc *sched.Scheduler
	var schedStore *schedstore.Store
	if cfg.Sched.Enabled {
		schedStore, err = schedstore.New(cfg.Data.Dir)
		if err != nil {
			log.Printf("[sched] 初始化定时存储失败: %v", err)
		} else {
			defer schedStore.Close()
			aiSvc.SetSchedStore(schedStore)
			schedSvc = sched.New(schedStore, bot)
			schedSvc.SetAgentRunner(aiSvc)
			bot.RegisterService(schedSvc)
			log.Printf("[sched] 定时任务服务已启用 (scheduleTool=%v, agentAction=true)", cfg.Sched.ScheduleTool)
		}
	}
	// 群娱 AI 任务的唯一注册入口：受群 AI 开关与每日频率上限约束。
	if communitySvc != nil && schedStore != nil {
		communitySvc.SetAgentTasks(community.NewAgentTasks(schedStore, sessStore, aiSvc.GroupAIEnabled, community.AgentTaskLimits{}))
	}
	// 注入技能管理器：system prompt 每轮读取最新技能；skill_workshop/skill_cloud 可读写。
	aiSvc.SetSkillManager(skillMgr)
	// 图像生成/TTS
	if cfg.Media.Enabled && cfg.Media.APIKey != "" {
		mediaClient := dashscope.New(dashscope.Config{
			BaseURL:     cfg.Media.BaseURL,
			APIKey:      cfg.Media.APIKey,
			ImageModel:  cfg.Media.ImageModel,
			TTSEndpoint: cfg.Media.TTSEndpoint,
		})
		aiSvc.SetMediaClient(mediaClient, cfg.Media.Voice)
		log.Printf("[media] 图像生成(%s) + TTS(%s) 已启用", cfg.Media.ImageModel, cfg.Media.TTSEndpoint)
	}

	// ACP: 调用 opencode 干活
	var acpClient *acp.Client
	if cfg.ACP.Enabled {
		acpClient = acp.New(acp.Config{
			Binary: cfg.ACP.Binary,
			Cwd:    cfg.ACP.Cwd,
		})
		if err := acpClient.Start(ctx); err != nil {
			log.Printf("[acp] opencode ACP 启动失败: %v", err)
			acpClient = nil
		} else if cfg.ACP.Tool {
			aiSvc.SetACPClient(acpClient)
			log.Printf("[acp] opencode ACP 已连接")
		}
	}
	// 后台预拉取模型列表(若已配置 provider)
	go func() {
		if aiSvc.HasDefaultModel() {
			if _, err := aiSvc.ModelRegistry().Fetch(ctx); err != nil {
				log.Printf("[ai] 预拉取模型列表失败: %v", err)
			} else {
				log.Printf("[ai] 已拉取 %d 个模型", len(aiSvc.ModelRegistry().List()))
			}
		} else {
			log.Printf("[ai] 未配置模型提供商, 等待主人配置")
		}
	}()

	// 文件管理服务 (自动保存收到的图片/文件, 提供上传能力)
	fileMgr := file.New(cfg.Data.Dir, bot, qq, permStore, cfg.Data.FileRetentionDays)
	if workspaces != nil {
		count, err := fileMgr.SetWorkspaces(workspaces)
		if err != nil {
			log.Fatalf("归档现有文件到工作区失败: %v", err)
		}
		log.Printf("[workspace] 已归档 %d 个缓存文件", count)
	}
	aiSvc.SetFileSaver(fileMgr.SaveMedia)
	bot.RegisterService(fileMgr)

	// 入群申请管理 (bot 是群管理时把申请发卡到群里, 群内命令审批)
	if cfg.GroupReq.Enabled {
		bot.RegisterService(groupreq.New(bot, permStore))
	}

	// 加载 MCP
	mcpMgr := mcp.New(&cfg.MCP)
	if err := mcpMgr.ConnectAll(ctx); err != nil {
		log.Printf("[mcp] 警告: %v", err)
	}
	for _, t := range mcpMgr.Tools() {
		aiSvc.AddTool(t)
	}
	log.Printf("[mcp] 注册 %d 个 MCP 工具", len(mcpMgr.Tools()))

	// 文件管理 AI 工具 (含 read_file/write_file/list_directory)
	for _, t := range fileMgr.Tools() {
		aiSvc.AddTool(t)
	}
	log.Printf("[file] 注册 %d 个文件工具", len(fileMgr.Tools()))

	// 系统命令工具 (run_command, 按 ai.command_review 进行 AI 审核或人工审批)
	aiSvc.AddTool(shell.NewShellToolWithWorkspaceAndTimeout(workspaces, time.Duration(cfg.AI.ToolTimeout)*time.Second))
	log.Printf("[shell] 注册系统命令工具 run_command (工具级超时 %ds)", cfg.AI.ToolTimeout)

	// 加载 .so 插件
	pluginMgr := plugin.New(cfg.Plugin.Dir)
	plugs, err := pluginMgr.LoadAll()
	if err != nil {
		log.Printf("[plugin] 警告: %v", err)
	}
	ps := plugin.NewService(plugs, aiSvc, bot, cfg, qq, permStore)
	ps.SetLoader(pluginMgr, cfg.Plugin.Dir)
	bot.RegisterService(ps)
	// 插件目录热加载监听(.so 变动自动重载)
	ps.StartWatcher(ctx)

	// 注册 AI 服务(最后注册, 兜底响应)
	bot.RegisterService(aiSvc)

	bot.Run()
	if schedSvc != nil {
		schedSvc.Start()
	}
	log.Printf("[gobot] %s 启动完成", cfg.Bot.Name)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Println("收到退出信号, 正在关闭...")
	bot.Shutdown()
	waitCtx, stopWaiting := context.WithTimeout(context.Background(), 35*time.Second)
	if err := bot.Wait(waitCtx); err != nil {
		log.Printf("等待进行中的任务退出: %v", err)
	}
	stopWaiting()
	// 后台工具是进程内的 goroutine：进程退出即丢失。这里只如实记录仍在
	// 运行的数量，执行记录里的 background 状态保留，不伪造完成。
	aiSvc.StopBackgroundTools()
	mcpMgr.Close()
	pluginMgr.Close()
	fileMgr.Close()
	if schedSvc != nil {
		schedSvc.Close()
	}
	if acpClient != nil {
		acpClient.Close()
	}
	cancel()
}

func cwd() string {
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	return dir
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

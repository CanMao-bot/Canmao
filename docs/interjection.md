# 群聊自动插话

开启 `mood.enabled`、`mood.proactive`，并由真实主人在群里 `/ai on` 后生效。风格为适度参与：有具体补充、能接住话题或明确需要关心时才开口。

普通群消息先进入独立的最近消息缓冲。调度器等待 6 秒安静窗口，持续聊天最多合并 20 秒，然后把尚未进入主会话的最近用户消息按时间顺序追加到群共享主会话，以“自动插话唤醒”提示运行完整主 agent 轮次：使用正常 system prompt、会话历史、记忆与非发言工具，由主 agent 判断是自然回复还是只输出 `[SILENT]`。纯表情、复读、命令、引用回复及定向 @ 消息不会触发插话；最近消息缓冲上限 40 条，单条最多 600 字。发言类工具（`qq_send_message`、`send_multiple_messages`、`send_group_message`、`send_file`、`qq_call_api`、`progress_note`、`ask_user`）在该轮被移除，最终是否发送仍由调度器统一裁决。模型失败、空回复或非法回复保持静默，没有随机搭话兜底。

插话只有一个后台工作线程；真正唤醒主 agent 时会短暂占用该群会话锁，但明确请求会立即取消正在生成的自动插话，且明确请求优先。群里出现更新消息、普通回复、关闭 AI 或程序退出也会使旧稿作废。群 AI 开关在调用模型前和发送前均重新检查。

成功发送后按 `cooldown_min_minutes` 到 `cooldown_max_minutes` 随机冷却（`care_cooldown_minutes` 字段保留兼容）。普通回复后至少暂停一分钟；相同内容不会重复发送；每群滚动一小时默认最多 6 次。冷却、上限和上次回复的标准化内容保存在运行目录 `interjections.json`，重启后继续生效。无法读取已有状态时停用自动插话并记录日志，避免重置上限。

静默后一分钟内不再评估，且必须有新消息才能触发下一次。失败采用 1、2、4、8、16 分钟的群退避，并对共享模型服务施加最长 10 分钟的全局退避；发送失败不占用成功配额，也不重发可能已送达的消息。超过两分钟的待处理批次丢弃。

可在 `mood` 配置：

```yaml
interject_quiet_seconds: 6
interject_max_wait_seconds: 20
interject_timeout_seconds: 45
interject_hourly_limit: 6
```

旧配置无需迁移，这些字段省略时使用上述默认值。`every_n` 仅保留为原有心情自主管理检查间隔，不再决定聊天插话。自动插话只唤醒 `session_mode: merged` 的群共享主会话，成功发送后会把回复追加到该会话；`separate` 模式不唤醒自动插话，也不会创建用户 0 的虚假会话。

日志使用 `[interject] outcome=... elapsed_ms=...`，可以区分成功、静默、过时、模型失败、发送失败，不记录聊天正文。`state_load_failed`、`state_save_failed`、`session_save_failed` 表示对应的持久化问题。

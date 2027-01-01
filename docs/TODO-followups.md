# 零散待办（不属于任何进行中的任务，谁顺手谁做）

- `store/session/run.go:77` 注释仍写「BeginRun 对同一 **OneBot** 消息去重」——
  OneBot 包已于 2026-12-08 删除，措辞应改为「同一 QQ 消息」（按 `msg_id`/事件 id 去重）。纯注释，无行为变更。
- 仓库缺 `.gitattributes`：`gofmt -l` 会因 CRLF 把 examples 标出来。建议加
  `*.go text eol=lf`，但要先确认没有依赖 CRLF 的文件。
- `docs/agent-roadmap.md` 里的文件行数是 2026-12-08 快照，改动后记得同步（别让它烂成假数据）。

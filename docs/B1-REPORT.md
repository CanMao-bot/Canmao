# B1 报告：提示词外置 + 工作/代码双模式

## 做了什么

- 提示词外置：`prompts/work.md`、`prompts/code.md`、`prompts/fragments/*.md`；`services/ai/promptstore.go`
  用 fsnotify 热加载（1s 防抖、整表原子替换），文件缺失/为空回退内置兜底并打 WARN。
  `prompts/vendor/codex/**` 连同 LICENSE-APACHE.txt 与 NOTICE.md 一起入库，NOTICE 记录派生变更。
- 双模式：`core/config.go` 增加 `ai.mode_default`/`ai.mode_locked`，`store/session` 持久化每会话
  `mode`；`/mode`（查询/切换/锁定拒绝）与 `switch_mode` 工具（返回旧模式、写会话日志、
  锁定群拒绝）都已实现；拼接顺序为 persona → mode → fragments → runtime → memory 注入。
- 模式真实生效：code 模式关闭心情插话与主动搭话，放宽 `run_command` 读取额度，
  审批/白名单/command_review 边界不变。
- code.md 按 vendor 基线本地化：换掉 Codex 身份与不存在的工具（apply_patch/update_plan 等），
  改为 Canmao 真实工具（run_command、workspace_*、read_file/write_file/list_directory、
  opencode_task、browser、desktop_screenshot、web_search/fetch_url 等），并加入 QQ 输出预算段。

commits：`6336245`（提示词外置）、`ec108da`（/mode 与 switch_mode）、`7768979`（code 模式行为差异）。

## 验收输出

B1 交付时 `go build ./...`、`go vet ./...` 为 0；`go test ./...` 仅 `services/web` 红
（微软商店 python3 别名桩，属 A2c/C1 范围）。C1 修完后当前三条命令全部 exit=0：

```
$ go build ./...
exit=0
$ go vet ./...
exit=0
$ go test ./...
exit=0
（全部包 ok）
```

## 已知遗留

- 无功能遗留。A2c/C1 的 python 桩修复已让 `go test ./...` 首次全绿。
- 本报告写入时工作树仍有他人未提交的 `.github/workflows/ci.yml`、`AGENTS.md` 与未跟踪的
  TASK/报告文件，均未触碰。
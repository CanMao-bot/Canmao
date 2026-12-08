# 归属与许可

本目录 `*.md` 复制自 **openai/codex**（https://github.com/openai/codex，main 分支）：

| 本地文件 | 上游路径 | 字节 |
|---|---|---|
| `gpt-5.2-codex_prompt.md` | `codex-rs/core/gpt-5.2-codex_prompt.md` | 7589 |
| `gpt-5.1-codex-max_prompt.md` | `codex-rs/core/gpt-5.1-codex-max_prompt.md` | 7589 |
| `gpt_5_2_prompt.md` | `codex-rs/core/gpt_5_2_prompt.md` | 21652 |

- 上游许可：**Apache License 2.0**（全文见 `LICENSE-APACHE.txt`）。
- 罐头喵 (Canmao) 主项目是 **MIT**。Apache-2.0 文本引入 MIT 项目是允许的方向，但必须：
  1. 保留上游许可与归属（本文件 + `LICENSE-APACHE.txt`）；
  2. 若对文件有修改，需在文件内注明变更（Apache-2.0 §4(b)）。
- 这些文件**只作为 `prompts/code.md` 的编写基线**，运行时不加载 vendor 副本。
  真正生效的 `prompts/code.md` 属于派作作品，必须在本文件末尾登记"参考了哪份、改了哪些段落"。

## 派生记录

- `prompts/code.md`：基线 = `gpt-5.2-codex_prompt.md`（80 行简版）。改动摘要：
  1. 身份段：删除 Codex CLI / GPT-5 自称，改为「罐头喵的代码模式」。
  2. 工具段：`rg`/`rg --files` 改为 Canmao 的 `workspace_rg`；`apply_patch` 改为
     `workspace_manage` / `write_file` / `opencode_task` 的等价做法；删除 `update_plan`
     计划工具段，改为"先做最小可验证一步"。
  3. 新增 Canmao 工具与审批说明：`workspace_read`、`workspace_manage`、`workspace_list`、
     `read_file`、`write_file`、`opencode_task`、`web_search`、`fetch_url`、`browser`、
     `desktop_screenshot`、`run_command`、`switch_mode`、`qq_send_message`；明确
     `run_command` / `write_file` / `opencode_task` 仍走既有审批与白名单。
  4. 新增「输出预算（关键）」：最终回答发往 QQ 群，禁止长篇 diff / 整段文件内容 /
     数百行日志；改动用「文件:行号 + 一句话」，日志只贴 3-5 行，长内容写工作区文件给路径。
  5. 新增「模式与协作」：代码模式关闭群聊插话与主动搭话；结束后用 `switch_mode` 切回 work
     并一句话告知用户。
  6. 保留基线约束：先读代码、最小 diff、不顺手重构、不破坏他人未提交改动、不做破坏性
     git 操作、改完跑测试并如实报告；保留代码审查与前端视觉要求（按 QQ 输出改写）。
  7. 删除与 CLI 展示相关的排版细则（ANSI/CLI 样式），改为 QQ 纯文本输出。

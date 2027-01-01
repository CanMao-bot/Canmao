# 群工作区

每个 QQ 群使用固定的 `data/workspaces/group_<群号>/`，所有成员共享。同一群的不同 AI 会话、`session_mode: separate`、`/new`、`/clear` 和 `/compact` 都不改变工作区。私聊独立使用 `private_<用户ID>/`，不会带入群聊或其他私聊。

默认启用，可在配置中设置：

```yaml
workspace:
  enabled: true
  dir: ""           # 默认data.dir/workspaces，相对目录以配置文件为准
  rg_binary: "rg"   # 可填写ripgrep可执行文件路径
```

AI 可使用这些工具，也可直接用自然语言提出请求：

| 工具 | 能力 |
| --- | --- |
| `workspace_info` | 查看当前工作区位置与附件目录 |
| `workspace_list` | 列出文件与目录，支持递归及分页 |
| `workspace_read` | 读取文本，支持字符分页与指定起始行 |
| `workspace_manage` | 写入、建目录、复制、移动、移入回收站 |
| `workspace_rg` | 用真实 ripgrep 搜索文本，返回相对路径与行号 |

例如：“在工作区建一个 notes 目录”“把讨论结果保存到 notes/计划.md”“在所有 Go 文件里搜索 TODO”“把旧草稿移到回收站”。路径默认相对于当前工作区，也接受本工作区内的绝对路径。工作区工具对主人也执行同样的目录限制，不能指定其他群的工作区，不能通过 `..`、符号链接、Windows 盘符或备用数据流越界。

文件修改沿用 Agent 中风险确认流程；读取、列目录和 `rg` 为只读，可直接调用。`write` 默认拒绝覆盖；显式 `overwrite: true` 时先把旧文件备份到 `.trash/`，返回 `backup_path`。`delete` 将文件或整个目录移至 `.trash/`，返回 `trash_path`，可再用 `move` 恢复。不能删除工作区根目录或回收站本身。未提供不可恢复的永久删除操作。

收到的图片、文件和工具生成的媒体会自动归档到 `attachments/`。升级时会复制已有、来源明确的缓存文件，不移动或删除原缓存，也不会覆盖同名工作区文件。工作区不参与 `file_retention_days` 的缓存清理。`send_file` 接受工作区文件的相对路径，例如 `notes/计划.md`，仍沿用原有发送审批。

Shell 和 opencode 省略工作目录时默认使用当前工作区，相对目录也以工作区为基准。真实主人发起的工具操作免审核；其他用户的 Shell 默认保留高风险审批，可用 `ai.command_review: ai` 改为独立 AI 逐条审核，失败时回退人工确认，opencode 保留高风险审批。两者均具有完整主机能力，工作目录不是系统进程沙箱。原有主人专用服务器文件工具继续按原有资源权限执行。

`workspace_rg` 需要安装 ripgrep，例如 Linux 用系统包管理器安装 `ripgrep`，Windows 可安装 ripgrep 并加入服务 PATH，或用 `rg_binary` 指定路径。支持正则、`fixed_strings`、`ignore_case`、`glob`（如 `**/*.go`）、路径范围和 `offset/limit` 分页。`workspace_read` 的 `line` 可直接查看命中行附近。

搜索只将通过工作区目录约束读取的文本交给 rg 的标准输入，不拼接 Shell 命令，也不让 rg 自行读取外部路径或全局 ignore 配置。跳过符号链接、二进制文件和回收站；每个文件最多 4 MiB，一次最多 2000 个文件、32 MiB 文本、20 秒。输出 `partial` 或 `skipped` 时请缩小路径范围继续搜索，不能把本批无匹配当作所有文件都没有匹配。

# TASK-A0：地基修复（CI 可跑 + SDK 迁移落 commit）

先读 `AGENTS.md`，尤其「执行纪律」一节——那是硬要求，本任务全程适用。

## 背景
QQ 官方 SDK 迁移已完成（`adapter/qqbot.go` 用 `github.com/tencent-connect/botgo`，旧 `adapter/onebot.go`、
`services/ai/qq_forward.go` 已删），但整个改动**一个 commit 都没有**：`git status` 有 146 处修改、
38 个未跟踪文件、7 个删除。另外 `go build ./...` 是失败的（examples 没有 `func main`），CI 地基不干净。

## 任务（严格三项，别多干）

### 1. 修 examples，让 `go build ./...` 通过
- 现象：`examples/echo/main.go`（52 行）、`examples/groupadmin/main.go`（227 行）都是 `package main` 但没有 `func main`。
- 先读这两个文件判断意图，再选一种：
  - 若它们本来就是"插件示例骨架" → 加 `//go:build ignore` 构建标签（这样 `go build ./...` 与 `go vet ./...` 都跳过）；
  - 若它们应当可运行 → 补 `func main()` 让它真能跑。
- **两个例子选哪种都要给出理由**（引用文件内容），不许凭感觉选。
- 注意 `examples/echo/` 下还有个 `go.mod`，确认它是不是独立模块导致的问题，如实说明。

### 2. 处理 `onebot/` 死代码
- 事实：全仓库没有任何文件 `import "gobot/onebot"`，而 README/config 已写明不再依赖 NapCat/OneBot。
- 处置：**先报告，别自作主张删**。列出该包三个文件（backend.go/config.go/protocol.go）的行数与用途，
  给出删除建议与风险，等确认。本步只写进报告。

### 3. 建最小 CI + 提交迁移
- 新增 `.github/workflows/ci.yml`：在 ubuntu 上跑 `go build ./...`、`go vet ./...`、`go test ./...`，
  设 `GOPROXY=https://goproxy.cn,direct`（若 CI 在境外可省略，说明你的选择理由）。
- 把 SDK 迁移提交成 commit：
  - 建议拆成 2 个 commit：① `refactor(qq): 接入官方 SDK botgo，移除 OneBot/自研转发`；② `ci: 增加最小构建与测试流水线`
  - **不许提交** `.local.*` 系列文件（那是本机工作产物，检查 .gitignore 是否已覆盖，没覆盖就在 .gitignore 补一行 `.local.*`，**不要提交**任何 `.local.` 开头的文件）
  - **不许提交** `config.yaml`（含真实凭据）；只提交 `config.example.yaml`
  - 提交前 `git status` 全量列一遍，报告里说明哪些被排除、为什么
- **不许 `git push`**，只在本地提交。

## 验收（你必须自己跑，贴原文输出）
```
go build ./...
go vet ./...
go test ./...
git log --oneline -5
git status --porcelain
```
最后 `git status --porcelain` 应当只剩你有意不提交的本地产物（`.local.*`、`config.yaml`、日志等），
不许出现源代码文件未提交的情况。

## 禁止
- 禁止修改任何业务代码逻辑（本任务只碰 examples、.gitignore、CI、git 提交）
- 禁止删除 `onebot/`（等确认）
- 禁止 push、禁止改历史（rebase/amend 已推送的 commit）
- 禁止为让测试变绿而调整断言

## 交付
按 AGENTS.md §9 的报告模板写，保存到 `docs/A0-REPORT.md`（UTF-8）。

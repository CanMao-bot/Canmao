# B23 报告：让子代理真的能在目标仓库里干活

三个 commit（前两个已提交，第三个含本报告）：

| # | commit | 内容 |
|---|---|---|
| ① | `5fed7cc` | workdir 按发起人权限分叉；空目录一律拒派；日志只打哈希 |
| ② | `081c3c0` | `goal` 漏传 `task_mode` 自动按 goal 处理；去重键策略可配 |
| ③ | 本 commit | goal 只有构建/编译类检查时判“检查过松”；测试；本报告 |

## 做了什么

### ① 工作目录：主人可指任意真实仓库，普通用户一条不放松（`5fed7cc`）

- `services/ai/subagent.go`
  - `subagentWorkDirWith`：按权限分叉。
    - 普通用户（`!privileged`）：仍走 `secureSubDir`（未改动），锁在会话根内；只额外加“非空”这一道收紧。
    - 主人/管理员（`privileged`，来自 `subagentCallerPrivileged` → `s.levelOf(...) >= levelSuper`，复用 `services/authority`，没有自己比 `MasterID`）：
      - 绝对路径 → `resolvePrivilegedWorkDir`，**不再要求落在会话根内**，但仍校验：存在、是目录、最终路径不是符号链接（`Lstat` + `EvalSymlinks` 后再 `Lstat`）。
      - 相对路径 → 仍按会话根解析（`secureSubDir`），`..` 逃逸照旧拒绝。
  - `ensureWorkDirUsable`：显式指定的目录 `ReadDir` 为 0 项 → 拒绝，报错原文“工作目录存在但为空，子代理无法在其中工作”。回调层（派发前）和 runner 层都会命中。
  - `hasProjectMarker`：会话根**之外**的目录必须含 `Cargo.toml` / `go.mod` / `package.json` / `.git` 之一；确实要在新目录从零建项目时用新参数 `workdir_allow_unmarked=true` 显式跳过。空目录即使跳过了也还是拒绝。
  - 未指定 `workdir`（空串）时行为与 B22 完全一致，普通用户也一样 —— 不把默认路径判死，避免“普通用户行为完全不变”被破坏。
  - `logSubagentWorkDir`：派发时打一行
    `[subagent] workdir resolved id=… requested=<相对路径|#hash|default> final=#hash outside_session=true|false`。
    绝对路径只留 8 位 sha256 前缀，**不把盘上路径写进日志**；`maskWorkDir` 有单测。
  - `spawn_subagent` 的工具描述与参数描述写明边界（谁能用绝对路径、非主人会被拒、空目录会被拒、标志文件与跳过参数），对应任务书“bot 连犯三次是因为描述没写”。
- `services/subagent/subagent.go` / `manager.go`：`Spec` / `RunRequest` 增加 `WorkDirAllowUnmarked`，由 manager 透传给 runner；其余语义不变。

### ② `goal` 漏传 `task_mode` 自动兜底 + 去重键可配（`081c3c0`）

- 参数依赖选择的是“自动按 goal 处理并说明”，不是“参数层报错”：
  - 真机 step 489/509/532 是**三个不同轮次**重犯同一个错，说明拒绝只会让模型重试；
  - 现在只传 `goal` / `goal_checks` / `goal_max_iterations` / `goal_token_budget` 而没传 `task_mode` 时，直接按 `task_mode=goal` 执行，返回里追加
    “（已自动按 task_mode=goal 处理：收到 goal 参数但未指定 task_mode）”。
  - 显式 `task_mode=normal|plan` 与 goal 参数同时出现仍然拒绝（真冲突）；`task_mode=goal` 但没有 `goal_checks` 仍然拒绝（没有检查就无法判定）。
  - 判定在参数解析处（`spawnSubagentCallback` 写进 `Spec.TaskMode`），不靠提示词。
- 去重（③）：
  - 键策略 `ai.subagent_dedup_key`：`task`（默认，等价 B22：scope + 归一化 task + goal 摘要）/ `strict`（再并入 `workdir` 与 `task_mode`）/ `off`（排障用）。未知值回落 `task`，不会因配置写错悄悄关掉去重。
  - TTL 仍由 `ai.subagent_dedup_ttl`（默认 600s）控制；两者都进启动日志与 `Limits`。
  - 命中重复派发：返回已有 `task_id`，打一行 `INFO subagent: spawn_dedup scope=… task_id=… status=… mode=…`（原来是 WARN，按任务书改成 INFO）。

### ③ goal 只有构建类检查 → “检查过松，不足以证明完成”（本 commit）

- `services/ai/goalcheck.go`：程序侧分类器。
  - 纯构建/编译：`cargo build|check|clippy`、`go build|vet`、`rustc/javac/gcc/clang/...`、`npm|pnpm|yarn|bun build`、`tsc`、`make/ninja/msbuild`、`cmake --build`、`dotnet build`、`mvn compile|package`、`gradle build`。
  - 内容断言：`grep/rg/findstr/Select-String`、`wc -l`/`Measure-Object`/`Get-Content`/`Test-Path`/`stat`、`diff/Compare-Object`、`go test|cargo test|pytest|…`、`assert/expect`、PowerShell 的 `-match/-eq/-contains` 等。
  - 内容断言优先：`cargo build && grep -c ...` 属于真验收，不会被误判。
- `judgeGoal`：先按 B22 拦自评脚本；再实际执行检查。**构建失败仍判 `failed`**；全部通过但整组检查都是构建类 → `GoalUndetermined`，detail 明写
  “验收检查全部是构建/编译类命令……判定为检查过松，不足以证明完成；空壳 crate 的 cargo build 同样返回 0，不能据此报验收通过”。
  摘要经 `goalResult` 走“无法判定：…”，不会出现“验收通过”。
- B22 的外部检查正对照测试同步加了一条内容断言（断言本身没改、没弱化）：外部检查仍能判定通过。

## 验收命令输出

最终工作区（= 第三个 commit 的树）：

```
> go build ./...            → 无输出（成功）
> go test ./... -count=1    → RUN1=PASS   （.local-b23-test1.log）
> go test ./... -count=1    → RUN2=PASS   （.local-b23-test2.log）
> go test ./... -count=1    → RUN3=PASS   （.local-b23-test3.log）
> go test ./... -count=1    → RUN4=PASS   （.local-b23-test4.log，提交后整洁树复跑）
```

另外把前两个 commit 用 `git archive` 导出到临时目录单独验证（不碰工作区）：

```
commit ① 5fed7cc: go build ./... OK；go test ./services/ai/ ./services/subagent/ -count=1 PASS
commit ② 081c3c0: go build ./... OK；go test ./services/ai/ ./services/subagent/ -count=1 PASS
```

无 `t.Skip`，无既有断言被删或弱化；唯一改动断言相关的一处是 B22 正对照补了内容断言（因为 ③ 起“只有构建检查”不再算通过）。

## 有证据

| 任务书要求 | 证据（测试 → 断言） |
|---|---|
| 主人可用绝对路径指向会话根之外 | `TestWorkDirPrivilegedAbsoluteOutsideSession`：解析结果 = `EvalSymlinks(repo)`，且 `workDirOutsideSession` 为 true |
| 普通用户一条不放松 | `TestWorkDirMemberCannotLeaveSession`：普通用户指向外部仓库被拒，错误含“不在允许的工作区内” |
| 空目录一律拒绝派发 | `TestWorkDirEmptyIsRejected`（主人空目录 / 会话根内空子目录 / 普通用户空目录三路）；`TestSpawnRejectsEmptyWorkDirBeforeQueueing`：回调返回“工作目录不可用…目录存在但为空”，`Stats().Submitted == 0`（任务一个都没建） |
| 默认（不传 workdir）行为不变 | `TestWorkDirEmptyIsRejected` 末尾断言 `subagentWorkDir(ctx, "") == root` |
| 会话根之外必须像真实项目，可显式跳过 | `TestWorkDirOutsideSessionRequiresMarkerUnlessAllowed`：无标志文件被拒（错误含“项目标志文件”）；`AllowUnmarked` 后成功 |
| 不是符号链接 | `TestWorkDirRejectsSymlink`：指向真实仓库的 symlink 被拒（本机已确认可创建符号链接，没有用 Skip 掩盖） |
| 日志不写绝对路径 | `TestWorkDirLogMasksAbsolutePaths`：绝对路径 → `#` + 8 位哈希、不含盘符；空值 → `default`；相对路径原样 |
| 传 goal 不传 task_mode 自动按 goal | `TestSpawnAutoGoalWhenTaskModeMissing`：返回含“已自动按 task_mode=goal 处理”，`Check(id).TaskMode == goal` |
| 两者都传 / 只 goal 无 checks / 都不传 | `TestSpawnExplicitGoalModeHasNoAutoNote`、`TestSpawnGoalWithoutChecksIsRejected`、`TestSpawnWithoutGoalStaysNormal`、`TestSpawnExplicitNormalWithGoalIsRejected` |
| 去重键与 TTL 可配 | `TestSpawnDedupKeyModeConfigurable`（strict 区分 workdir、off 关闭、未知值回落 task、大小写/空白归一）＋既有 `TestSpawnDedupExpiresAfterTTL`、`TestSpawnDeduplicatesSameTaskInScope` |
| 构建类检查不足以证明完成 | `TestBuildOnlyGoalChecksAreTooLoose`：`cargo build` 成功但 verdict=`undetermined`，detail 含“检查过松”“不足以证明完成”，不含“验收检查通过”，摘要含“无法判定” |
| 正对照：加内容断言后照常通过 | `TestBuildPlusContentAssertionIsAccepted`：`cargo build` + `wc -l` → `satisfied` |
| 构建失败不因“过松”降级 | `TestBuildOnlyCheckFailureStillFails`：verdict=`failed`，detail 含“验收检查失败” |
| 分类器本身 | `TestClassifyGoalCheck`：12 条命令逐条断言，另测 `goalChecksOnlyBuild` 的全构建/混合/空三态 |

## 不能确认

- **真机未验。** 本报告不声称“已验证生效”。唯一算数的证据是小炎部署后派 `workdir="E:\workspace\logagent-rs"` 的子代理、核对 `crates/la-model/src/lib.rs` 从 9 行变多。我这边只证明到：代码可编译、上述单测/集成测试在最终树上连跑三遍全绿。
- “检查过松”是**命令文本分类**，不是语义分析：内容检查藏在外部脚本里时，程序只能判“非纯构建”（不报过松），无法判断该脚本是否严格；这类脚本仍受 B22 闸门约束（自写脚本不采信）。
- 项目标志文件检查**只覆盖会话根之外的绝对路径**。会话根内（含普通用户目录）只查非空、不查标志文件 —— 这是为了不改变普通用户既有行为，代价是根内的“假项目目录”只能靠非空挡住。
- 未指定 `workdir` 时不做非空检查，默认仍指向会话根（行为不变）。如果会话根本身是空的，子代理仍可能空跑，但不会再假装“指向了某个仓库”。
- 主人/管理员判定复用 B20 的梯子，`levelSuper` 及以上都算；按 B20 的产品规则 QQ 群主 == 超管，所以群主也能用绝对路径。这是既有规则的自然延伸，本轮没有额外收紧。
- 符号链接测试依赖运行环境允许创建 symlink（本机 Administrator 下已验证）；换到禁止 symlink 的机器上该用例会失败，我没有加 `t.Skip`。

## 部署后小炎要做的（任务书 §5 原样）

1. `workspace.dir` 保持 `""`（已回滚），我没有动它。
2. 派一个 `workdir="E:\workspace\logagent-rs"` 的子代理，核对 `crates/la-model/src/lib.rs` 行数是否从 9 变多 —— 这是唯一算数的证据。
3. 再试两条拒绝路径：空目录、非主人用户。
4. `E:\workspace\logagent-rs\.git\hooks` 的 pre-commit/pre-push 守卫我没有删、没有绕过；本次改动也没有碰 `E:\canmao-rehearsal\`、`config.yaml`、`providers.json`、`prompts/`。

# TASK-C1：两件收尾小事（先出 commit，报告最后写）

B1 和 A2b 都验收过了，做得不错。这次就两件小事实事求是做完。

## 第 1 件（优先，价值最高）：修 pythonCommand 信任商店桩

即 `TASK-A2c.md` 的内容，照它做。要点回顾：
- 实测：`where python3` 命中 `WindowsApps\python3.exe`（微软商店安装别名桩），
  执行返回 **9009** 并打印 "Python was not found"；而 `python --version` 正常（3.14.7）。
  于是 `go test ./...` 里 `gobot/services/web` 一直是红的。
- `pythonCommand()` 目前只信 `exec.LookPath` → 选中了不可用的桩。这是**真实用户会遇到的 bug**，
  不是本机环境问题（Windows 出厂自带这些别名）。
- 要求：
  1. LookPath 之后必须**实际探测退出码**（跑 `--version` 或 `-c "print(1)"`）。
  2. 候选顺序 `python3` → `python` → `py -3`，`py` 启动器的调用参数要正确。
  3. 全部候选不可用时返回明确错误，信息里提示"可能是 Windows 应用执行别名桩，
     可在 设置→应用→高级应用设置→应用执行别名 关闭"。
  4. **测试必须构造"能被 LookPath 找到、但执行返回 9009"的伪 python3**
     （临时目录 + 一个立刻退出码 9009 的可执行文件/批处理，测完清理），
     断言系统回退到真 Python 而不是选中桩。
  5. 允许你改 `services/web`（这项明确批准）。
- 目标：`go test ./...` **全绿**（这是自 A0 以来第一次，务必确认）。

## 第 2 件：给提示词拼接顺序加一条锁行为的测试

现状：`services/ai/service.go:788` 是把 runtime 段最后追加，顺序本身是对的，
但 `promptstore_test.go` 只放了 `MODE_WORK_MARKER` / `FRAGMENT_MARKER` 这类标记，
**没有一条测试明确断言"顺序不可颠倒"**。这种约束没有测试保护，将来一定被改坏。

要求（只加测试，不改实现，除非你发现实现真的错了）：
- 断言最终 system prompt 里各段**出现位置的先后关系**：
  persona/身份段 < mode 段（work 或 code 的标记）< fragments 标记 < runtime 动态段（时间/群信息）< memory 注入段。
- 用可定位的唯一标记串构造假提示词文件，断言 `strings.Index(a) < strings.Index(b)`，
  并断言"若把 runtime 段插到 mode 之前，测试会失败"（即覆盖到回归意图）。
- 覆盖两种模式各一条（work / code），确保 code 模式也满足同一顺序契约。

## 纪律（照旧）
- **先 commit 再写报告**：第 1 件一个 commit，第 2 件一个 commit，各自完成后立刻提交。
- 不许 `git push`；不许改 `config.yaml`；不提交 `.local.*` 与 `data/`。
- 不许删/弱化既有断言；不许 `t.Skip` 绕过（第 1 件里的"真没 Python 才跳过"按 A2c 原文执行，
  且必须打印跳过原因）。
- 同一错误失败 3 次停下报告，说明卡在哪、需要我提供什么。

## 交付
1. 两个 commit 的 hash + 各自改了哪些文件。
2. 复跑并贴退出码与关键输出：`go build ./...`、`go vet ./...`、**`go test ./...`**（这次要全绿）。
3. 最后补写 `docs/B1-REPORT.md`（简短即可：三节——做了什么 / 验收输出 / 已知遗留）
   和 `docs/C1-REPORT.md`。UTF-8，禁止 PowerShell `>` 重定向。
   **报告缺失不算任务失败**，commit 和测试才是硬交付。

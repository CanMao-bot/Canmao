# C1 报告：Python 候选探测 + 提示词顺序锁测试

## 做了什么

1. `services/web/browser.go`：新增 `probePython`，候选 `python3` → `python` → `py -3`
   在 `exec.LookPath` 命中后实际执行 `-c print(1)` 探测退出码与输出，非 0 就换下一个。
   全部失败时错误信息列出被拒候选原因，并提示退出码 9009 / "Python was not found"
   可能是 Windows 应用执行别名桩，可在 设置→应用→高级应用设置→应用执行别名 关闭。
   `pythonFixture` 仅在确实没有可用 Python 时跳过，并打印原因。
2. 新增 `services/web/pythoncommand_test.go`：临时目录构造"LookPath 能找到但执行返回 9009"
   的伪 python3，先自检夹具确实返回 9009，再断言 `pythonCommand` 跳过它、回退到真 Python；
   另一条断言全部候选失败时错误信息含 9009 与应用执行别名提示。
3. `services/ai/promptstore_test.go`：新增 work/code 两条顺序锁测试，用唯一标记串按
   persona < mode < fragments < runtime(身份/安全规则) < 长期记忆注入段 逐个比较
   `strings.Index`；并用一份"runtime 插到 mode 之前"的假提示词验证断言会失败。实现未改动。

commits：`2558a03`（python 探测）、`8f15b75`（提示词顺序测试）。

## 验收输出

```
$ go build ./...
exit=0
$ go vet ./...
exit=0
$ go test ./...
exit=0
ok  gobot/adapter / core / services/acp / ai / community / file / groupreq /
    memory / plugin / sched / shell / web / workspace / store/...
```

`services/web` 由红转绿；第 1 件完成后单独跑过一次 `go test ./...`，退出码同为 0。

## 已知遗留

- `web.python` 显式配置仍直接信任（用户手动指定，不做探测）。
- `gofmt -l services/ai` 仍列出 `mode_behavior_test.go`、`mode_test.go`（B1 既有行尾问题，
  本次未触碰）。
- 工作树中他人未提交的 `.github/workflows/ci.yml`、`AGENTS.md` 及未跟踪 TASK/报告文件未提交。
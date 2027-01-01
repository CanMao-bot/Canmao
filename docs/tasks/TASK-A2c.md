# TASK-A2c（最后做）：修 pythonCommand 信任微软商店别名桩的 bug

详见 TASK-A2.md 第 6 项。要点：
- `where python3` 命中 `WindowsApps\python3.exe` 商店桩，执行返回 9009；`python --version` 正常（3.14.7）。
- `pythonCommand()` 只信 `LookPath` → 选中了不可用的桩，导致 `go test ./...` 里 `services/web` 红。
- 要求：LookPath 之后必须实际探测退出码；候选 `python3`→`python`→`py -3`；
  全部不可用时错误信息提示"可能是 Windows 应用执行别名桩"；
  测试要构造"能被找到但执行返回 9009"的伪 python3，断言回退到真 Python。
允许改 `services/web`。验收必须让 `go test ./...` **全绿**。一个 commit，不许 push。

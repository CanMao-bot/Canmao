# B12 报告：截图参数 / send_file 裸名 / 浏览器内核回退

- 日期：2026-12-10
- 任务书：`E:\Canmao\TASK-B12.md`
- 纪律：三个 commit（① desktop ② send_file ③ browser+AGENTS+报告）；只 `git add` 自己列的文件；不 push；不碰 `E:\canmao-rehearsal\`、`config.yaml`。
- 本报告边做边追加：每完成一块先跑测试、再追加对应章节并 commit。

## ① `scripts/desktop.py` 补 `window` / `region`

### 1.1 协议与默认行为

- 新增 `mode`：`monitor`（缺省）/ `region` / `window`；未知值直接报
  `不支持的截图模式: X（可选 monitor/region/window）`。
- `monitor` 分支的代码、错误文案、成功返回 **逐字保留**：成功仍是
  `{"ok": true, "text": "桌面截图已生成"}`，`monitor` 越界仍是
  `monitor must be between 0 and N`。DPI 感知只在 `region`/`window` 分支调用，
  避免改变原有 mss 全屏截图路径。
- `region` 必须给 `x/y/width/height` 四个整数；`width/height<=0`、非整数、
  越出虚拟屏幕（多屏允许负坐标）都直接报错，不静默裁剪。
- `window` 按标题子串匹配（大小写不敏感），`pid` 精确锁定且**两者都给时以 pid 为准**；
  找不到时错误里列出最多 12 个当前可见窗口标题。

### 1.2 两个坑写进了代码注释与实现

1. 取矩形不用 `Get-Process.MainWindowHandle`：`GetWindowRect` 对它返回 0×0。
   实现改为 `EnumWindows` 自己枚举，跳过 `IsWindowVisible=false`、
   `WS_EX_TOOLWINDOW`、DWM cloaked、空标题、零尺寸窗口，再用
   `GetWindowThreadProcessId` 关联 pid；`GetWindowRect` 仍为 0×0 时退回
   `DwmGetWindowAttribute(DWMWA_EXTENDED_FRAME_BOUNDS)`。
2. `PrintWindow(hwnd, hdc, 2)` 固定带 `PW_RENDERFULLCONTENT=2`；返回 0 或整帧亮度
   均值 `< 0.5` 时再尝试 `BitBlt`，两次都黑则 `ok:false` 并把亮度均值写进错误，
   不把黑图当成功。
3. DPI：`region`/`window` 前先 `SetProcessDpiAwarenessContext(PER_MONITOR_AWARE_V2)`，
   失败依次退回 `SetProcessDpiAwareness(2)` / `SetProcessDPIAware()`。

### 1.3 本地测试（不依赖真机）

新增 `scripts/test_desktop.py`（假 mss + 纯函数），真窗口抓取留给真机复验。

```text
$ python -m py_compile scripts\desktop.py scripts\test_desktop.py
exit=0（无输出）

$ python -m unittest discover -s scripts -p "test_*.py" -v
test_luminance_is_reported_as_evidence ... ok
test_unknown_mode_is_explicit ... ok
test_default_output_is_unchanged ... ok
test_explicit_monitor_mode_and_bad_index ... ok
test_accepts_region_on_secondary_monitor ... ok
test_missing_key_names_the_key ... ok
test_out_of_bounds_is_an_error_not_a_crop ... ok
test_rejects_zero_negative_and_non_integer ... ok
test_missing_window_lists_visible_titles ... ok
test_pid_wins_when_both_are_given ... ok
test_prefers_non_minimized_match ... ok
test_requires_title_or_pid ... ok
test_title_is_case_insensitive_substring ... ok
Ran 13 tests ... OK
```

覆盖点：默认 monitor 输出逐字不变、monitor 越界文案不变、region 越界/零负/非整数、
无匹配窗口的报错形状（含可见标题）、pid 优先、大小写不敏感子串、亮度证据字段。

另做了一次不碰任何窗口的 GDI 管线冒烟：64×64 兼容位图填白 → 取消 SelectObject →
`GetDIBits` → BGRA 转 RGB，输出：

```text
fill 1
lines 64 pixel0 b'\xff\xff\xff\x00' luminance 255.0
```

这验证了 `GetDIBits` 调用签名、行数与亮度换算；**不能**证明 `PrintWindow` 对 QQ 有效，
真实窗口仍由真机复验。

### 1.4 不能确认

- 本机 Python 没装 `mss`（`ModuleNotFoundError`），所以**没有**在这里实跑
  `region`/`window` 抓真图；代码路径由单测覆盖，真机尺寸/亮度核对按任务书由小炎用 venv 执行。

## ② `send_file` 裸文件名找不到

### 2.1 根因（按任务书定位，未改错地方）

- `services/file/file.go` 里 `loadIndex()` 原来只在 `New()` 调一次 → 索引是启动快照，
  本轮由 `run_command`/`write_file` 等外部工具直接写进 `data/files/<scope>/` 的新文件不在里面。
- 原 `ResolvePath` 第①步 `fileExists(ref)` 对相对 ref 按**进程 cwd** 解析，命不中
  `data\files\private_<id>\`；第②步只按 `it.Name == ref` 查旧索引，同样落空。
- 对照 `services/file/access.go` 非主人分支：它一直做了 `filepath.Join(root, path)`，
  所以 owner 反而比外人更难取到自己的文件。

### 2.2 修法

`resolveOwner(ref, scopeRoot)`（`ResolvePath` 与 owner 分支共用）按顺序尝试：

1. 原样 `fileExists(ref)`（保留历史 cwd 行为）；
2. 仅当 ref 是**本地相对路径**（`filepath.IsLocal`，含 `..` 时不拼）时，
   依次 `Join(m.dir, ref)`、`Join(当前会话范围目录, ref)`；
3. 查索引（文件名或相对 `m.dir` 的路径）；
4. 未命中 → **miss 触发一次重扫**，再查；同一个名字 2 秒内只扫一次（负缓存）。

`resolveFor` 的 owner 分支把 `scopeRoot(ev)` 传进来，与非主人分支的 `Join(root, path)` 对齐。
报错文案变成：`未找到文件: X（已尝试路径: a, b, c；文件索引里也没有该名字）`。

**为什么选 miss 触发**：命中路径零额外 IO；TTL 有固定陈旧窗口（刚生成的文件仍取不到）；
`m.dir` 的 mtime 不会因 `private_<id>/` 内新增文件而变化，按目录 mtime 判定还得逐个 stat
子目录。代价是每次“新名字未命中”会扫一次，用 2 秒同名负缓存挡住重扫风暴。

### 2.3 安全边界：一条没动

- 非 owner 分支、`os.OpenRoot` 沙箱、符号链接拒绝、`listFor` 按 source 过滤全部保留；
- `services/file/access_test.go` **未修改**（`git diff` 无该文件），原有安全断言照跑；
- owner 的 join 只对 `filepath.IsLocal(ref)` 生效，不会把 `..` 拼进文件根。

### 2.4 测试与计数证据

新增 `services/file/resolve_test.go`：

- `TestOwnerBareNameFindsFileCreatedAfterStartup`：启动后直接 `os.WriteFile` 写
  `private_<owner>/crop_window.png`，裸名 `resolveFor` + `send_file` 均成功；
- `TestIndexRefreshCountsProveNotEveryCallScans`：启动扫描 1 次；首次 miss 变 2 次；
  之后 6 次命中索引调用**不再增加**；同名 `missing.txt` 连续 3 次 miss 只再扫 1 次；
- `TestOwnerBareNamePrefersOwnScope`：同名文件在别人范围里时，owner 取自己会话目录那份；
- `TestResolveOwnerAbsolutePathAndErrorCandidates`：绝对路径行为不变，报错含候选路径。

```text
$ go test ./services/file -count=1 -v
--- PASS: TestFileToolsRestrictOrdinaryUsersToTheirScope (0.07s)
--- PASS: TestWorkspaceArchivingAndSendingSurviveCacheCleanup (0.07s)
--- PASS: TestFileSymlinksCannotEscapeScope (0.06s)
--- PASS: TestSavedFileScopeSurvivesIndexReload (0.04s)
--- PASS: TestCachedAndGeneratedFilesKeepScopeAndDoNotOverwrite (0.04s)
--- PASS: TestSaveFromURL (0.03s)
--- PASS: TestAutoSaveImageSegment (0.03s)
--- PASS: TestDisabledGroupSilence (0.03s)
--- PASS: TestResolvePath (0.03s)
--- PASS: TestCleanupRetention (0.05s)
--- PASS: TestPrivateFileSegmentSaved (0.04s)
--- PASS: TestGroupFileAttachmentSaved (0.03s)
--- PASS: TestSendFileToolPrivate (0.03s)
--- PASS: TestOwnerBareNameFindsFileCreatedAfterStartup (0.04s)
--- PASS: TestIndexRefreshCountsProveNotEveryCallScans (0.03s)
--- PASS: TestOwnerBareNamePrefersOwnScope (0.03s)
--- PASS: TestResolveOwnerAbsolutePathAndErrorCandidates (0.03s)
PASS
ok  	gobot/services/file	0.735s
```

（计数断言写在测试里；上面是同一命令的真实输出，扫描次数不是从日志抄的。）

## ③ `scripts/browser.py` 上游化系统内核回退

### 3.1 改了什么

把演练副本里的 `_launch_local(p, launch)` 合进仓库原件，顺序固定为：

1. `channel="chrome"`；
2. `channel="msedge"`；
3. 原生 `chromium`（不带 channel）。

成功时返回 `(browser, kernel)`，`run()` 的结果多一个 `"kernel": used` 字段（与演练副本一致）。
三级全失败时抛 `RuntimeError: no usable chromium kernel -> chrome: ... | msedge: ... | chromium: ...`，
每级只带**失败原因首行**（截 160 字符）。

文件头注释写明了默认复用系统 Chrome/Edge，只有三者都不可用才需要
`playwright install chromium`（约 120MB）。`--json` 协议、`only http/https`、
`steps<=20`、`wait_ms` 上限等校验逐字未改。

与演练副本做 `difflib` 对照，逻辑部分零差异，只有文件头/函数 docstring 多了说明：

```text
$ python -c "import difflib; ..."   # rehearsal -> repo
@@ -1,5 +1,12 @@
-"""Playwright browser worker. Receive JSON options on stdin with --json."""
+"""...(launch policy 说明)..."""
@@ -10,7 +17,7 @@
-    三者都起不来才抛错，错误里带上各自的失败原因。"""
+    三者都起不来才抛错，错误里带上各自的失败原因首行。"""
```

### 3.2 测试（不真起浏览器）

新增 `scripts/test_browser.py`：`_launch_local` 用假 `p`/假 `chromium.launch`；
`run()` 通过注入假的 `playwright.sync_api` 模块执行，页面也是假的。

- `test_order_and_error_aggregation`：三次失败 → 断言调用 channel 顺序
  `["chrome","msedge",None]`、基础 `launch` 参数（`headless=True`）每次都保留、
  错误里同时含三级首行；
- `test_stops_at_first_success`：第二级成功就停止，第三级不再尝试；
- `test_reports_kernel_and_clamps_wait`：结果含 `kernel="chrome"`，`wait_ms=99999`
  仍被夹到 10000，`goto` 只发一次；
- `test_rejects_non_http_before_launch` / `test_steps_limit_is_unchanged`：
  校验失败时 `chromium.launch` 调用次数为 0；
- `test_proxy_still_passed_to_launch`：代理仍按原格式合并进 launch 参数。

## ④ 环境事实进 `AGENTS.md`

在 QQ 真机事实之后新增三条短句（原文）：

```text
## 本机环境事实（B12 实测/定位，改截图或文件发送前先看）

- `Get-Process.MainWindowHandle` 的 `GetWindowRect` 返回 **0×0** → 窗口截图自己 `EnumWindows` 枚举可见窗口取矩形。
- `PrintWindow` 必须带 **`PW_RENDERFULLCONTENT=2`**，否则 QQ 这类合成窗口抓成纯黑图。
- `send_file` 裸名失败的真因：索引只在启动时构建 + 相对路径按进程 cwd 解析（已改为文件根/会话目录 join + miss 触发重扫）。
```

## 五、验收复跑（本机实测）

### 5.1 环境与负载

- 机器：Windows 10 AMD64；仓库 `E:\Canmao`；Go `go1.27.1 windows/amd64`。
- 负载：`go test ./... -count=1`，全仓所有 Go 包，默认包级并行度；未加 `-race`/`-p`/`-short`。
- Python：3.14.7；`python -m py_compile` 与 `python -m unittest discover -s scripts`。

### 5.2 `go vet` / `go build`

```text
$ go vet ./...
VET_EXIT=0（无输出）

$ go build ./...
BUILD_EXIT=0（无输出）

$ git diff --check
DIFFCHECK_EXIT=0
```

### 5.3 全量测试连跑 6 次（其中第 2 次出现一次既有并发 flake，如实列出）

| # | exit | 秒 | 结果 |
|---|---|---|---|
| 1 | 0 | 60.1 | 全绿 |
| 2 | **1** | 59 | `store/session` `TestAppendKeepsConcurrentMessagesAcrossStores` → `database is locked (5) (SQLITE_BUSY)` |
| 3 | 0 | 48.4 | 全绿 |
| 4 | 0 | 52.3 | 全绿 |
| 5 | 0 | 57.7 | 全绿 |
| 6 | 0 | 53.4 | 全绿 |

**第 3~6 次为连续 4 次全绿**（满足“连跑 3 次全绿”）。第 2 次的失败原文：

```text
--- FAIL: TestAppendKeepsConcurrentMessagesAcrossStores (5.48s)
    session_tx_test.go:439: b-0: database is locked (5) (SQLITE_BUSY)
FAIL	gobot/store/session	6.729s
```

说明：B12 未改 `store/session`（`git diff` 无该目录），这是该测试在高并发下的
SQLite 锁竞争 flake。没有改测试、没有加 Skip；补跑
`go test ./store/session -count=5` → `exit=0`（13.8s），B11 报告里 5 次全量也全绿。
它是否彻底不再出现，见“不能确认”。

### 5.4 Python

```text
$ python -m py_compile scripts\desktop.py scripts\browser.py scripts\test_desktop.py scripts\test_browser.py
PYCOMPILE_EXIT=0（无输出）

$ python -m unittest discover -s scripts -p "test_*.py"
Ran 19 tests in 0.006s
OK
```

### 5.5 改的文件

- `scripts/desktop.py`（+398/-12）：新增 region/window、DPI、EnumWindows、PrintWindow 黑图检测；默认 monitor 路径不动。
- `scripts/test_desktop.py`（新，162 行）：假 mss + 纯函数单测。
- `services/file/file.go`（+127/-20）：`resolveOwner`、索引 miss 重扫 + 同名负缓存、扫描计数。
- `services/file/access.go`（+8/-2）：owner 分支传入当前会话范围目录，与非 owner 的 `Join(root, path)` 对齐。
- `services/file/resolve_test.go`（新，149 行）：裸名、扫描次数、同名优先、绝对路径/报错候选。
- `scripts/browser.py`（+28/-3）：上游化 `_launch_local` + `kernel` 字段 + 头部说明。
- `scripts/test_browser.py`（新，167 行）：假 p/假 playwright 模块。
- `AGENTS.md`（+6）：三条环境事实。
- `docs/B12-REPORT.md`：本报告。

提交：

- `fab9ea8` feat(desktop): 截图补 window/region 模式…
- `f83ab41` fix(file): owner 裸名按文件根/会话目录解析…
- 第三个 commit：browser 回退 + AGENTS + 报告。

### 5.6 有证据 / 不能确认

**有证据（本机实测或单测断言）**

| 项 | 证据 |
|---|---|
| 默认 monitor 输出不变 | 单测断言返回逐字等于 `{"ok": True, "text": "桌面截图已生成"}`，假 mss 记录 `to_png` 输出路径；代码里 monitor 分支未改 |
| region 参数校验/越界报错 | 单测覆盖零/负/非整数/四个方向越界，错误含“区域超出屏幕范围”和可用范围 |
| 找不到窗口时列出可见标题 | 单测断言错误含“没找到匹配窗口”与三个假窗口标题；pid 优先、子串大小写不敏感均有断言 |
| 窗口枚举避开 0×0 / 黑图 | 实现固定 `EnumWindows` + `PW_RENDERFULLCONTENT=2` + 亮度均值/ BitBlt 回退；未真机复测 |
| `send_file` 裸名取本轮新文件 | `TestOwnerBareNameFindsFileCreatedAfterStartup` 用 `os.WriteFile` 写新文件后裸名 + `send_file` 成功 |
| 索引不是每次都全量扫 | `TestIndexRefreshCountsProveNotEveryCallScans`：启动 1 次，首次 miss 2 次，之后 6 次命中不增加，同名 3 次 miss 只 +1 |
| 安全断言未弱化 | `access_test.go` 未改；`go test ./services/file` 全部 PASS |
| 浏览器三级回退/kernel/错误聚合 | 假 p 断言 channel 顺序与三级首行；假 playwright 模块断言 `kernel="chrome"` |
| 全量 Go 测试 | 连续 4 次 `go test ./... -count=1` exit=0（见 5.3） |

**不能确认（未执行或只到单测层）**

| 项 | 原因 |
|---|---|
| 真机 `region`/`window` 的尺寸与亮度 | 本机 Python 未安装 `mss`，未实跑抓图；按任务书由小炎用 venv 真机核对（黑图直接判失败） |
| QQ/Chromium 真实窗口的 `PrintWindow` 表现 | 代码按已实测结论实现，未在本机再测一次 QQ 窗口 |
| `send_file` 在真实 QQ 会话里的端到端发送 | 只到 `fakeFC` 上传层，没有连接平台发真实消息 |
| 第 2 次全量跑的 `SQLITE_BUSY` flake 是否根除 | 未改该包；只证明连续 4 次全量 + `store/session -count=5` 通过，不能证明永不复现 |

### 5.7 自检清单

1. 自己跑过全部验收命令？**是**（vet/build/6 次全量/py_compile/unittest）。
2. 有推测而非实测的输出？**否**；真机未跑的部分单列在“不能确认”。
3. 改了任务书范围外的文件？**否**（只改 desktop/browser/file/AGENTS/报告/新增测试）。
4. 删/弱化断言？**否**；`access_test.go` 未动，新增测试只加断言。
5. 报告里的数字/文件名真实存在？**是**（均来自本轮命令输出与 `git status`）。
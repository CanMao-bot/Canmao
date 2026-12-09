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
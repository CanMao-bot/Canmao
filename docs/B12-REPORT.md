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
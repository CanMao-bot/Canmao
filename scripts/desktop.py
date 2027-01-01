#!/usr/bin/env python3
"""Capture the interactive desktop using mss, without displaying a window.

Protocol: JSON on stdin, one JSON line on stdout. Failure => {"ok": false, "error": ...}
and exit 1. Supported modes:

    {"mode": "monitor", "monitor": 0, "output": "..."}      # default, unchanged
    {"mode": "region", "x": 10, "y": 20, "width": 700, "height": 500, "output": "..."}
    {"mode": "window", "title": "QQ", "pid": 1234, "output": "..."}

Window notes (do not "simplify" these away -- both were measured on the real box):

1. Do NOT take the rectangle from Get-Process.MainWindowHandle: GetWindowRect on that
   handle returns 0x0 here. Enumerate top-level windows with EnumWindows ourselves,
   skip IsWindowVisible=false / WS_EX_TOOLWINDOW / cloaked / zero-size windows, and
   associate each handle with its process via GetWindowThreadProcessId.
2. PrintWindow MUST be called with PW_RENDERFULLCONTENT=2. Chromium/DirectComposition
   windows such as QQ render as a pure black bitmap without that flag. A black frame is
   not a success: we report the mean luminance and retry with BitBlt before failing.
3. DPI: call SetProcessDpiAwarenessContext(PER_MONITOR_AWARE_V2) before touching screen
   coordinates, otherwise Windows virtualizes coordinates on scaled displays and the
   region/window crop is offset (the owner's box uses a non-integer scale, e.g.
   969x727 at 442,141).

Without the new keys the monitor path produces exactly the same result as before.
"""
import ctypes
import json
import sys


class WindowNotFound(ValueError):
    """No visible window matched; the message lists visible titles for retry."""


def _is_windows():
    return sys.platform == "win32"


if _is_windows():
    from ctypes import wintypes

    class _RECT(ctypes.Structure):
        _fields_ = [("left", ctypes.c_long), ("top", ctypes.c_long),
                    ("right", ctypes.c_long), ("bottom", ctypes.c_long)]

    class _BITMAPINFOHEADER(ctypes.Structure):
        _fields_ = [
            ("biSize", wintypes.DWORD), ("biWidth", ctypes.c_long),
            ("biHeight", ctypes.c_long), ("biPlanes", wintypes.WORD),
            ("biBitCount", wintypes.WORD), ("biCompression", wintypes.DWORD),
            ("biSizeImage", wintypes.DWORD), ("biXPelsPerMeter", ctypes.c_long),
            ("biYPelsPerMeter", ctypes.c_long), ("biClrUsed", wintypes.DWORD),
            ("biClrImportant", wintypes.DWORD),
        ]

    _USER32 = ctypes.WinDLL("user32", use_last_error=True)
    _GDI32 = ctypes.WinDLL("gdi32", use_last_error=True)
    _DWMAPI = ctypes.WinDLL("dwmapi", use_last_error=True)
    _WNDENUMPROC = ctypes.WINFUNCTYPE(wintypes.BOOL, wintypes.HWND, wintypes.LPARAM)

    _USER32.EnumWindows.argtypes = [_WNDENUMPROC, wintypes.LPARAM]
    _USER32.EnumWindows.restype = wintypes.BOOL
    _USER32.GetWindowTextW.argtypes = [wintypes.HWND, wintypes.LPWSTR, ctypes.c_int]
    _USER32.GetWindowTextW.restype = ctypes.c_int
    _USER32.GetWindowTextLengthW.argtypes = [wintypes.HWND]
    _USER32.GetWindowTextLengthW.restype = ctypes.c_int
    _USER32.IsWindowVisible.argtypes = [wintypes.HWND]
    _USER32.IsWindowVisible.restype = wintypes.BOOL
    _USER32.IsIconic.argtypes = [wintypes.HWND]
    _USER32.IsIconic.restype = wintypes.BOOL
    _USER32.GetWindowLongW.argtypes = [wintypes.HWND, ctypes.c_int]
    _USER32.GetWindowLongW.restype = ctypes.c_long
    _USER32.GetWindowThreadProcessId.argtypes = [wintypes.HWND, ctypes.POINTER(wintypes.DWORD)]
    _USER32.GetWindowThreadProcessId.restype = wintypes.DWORD
    _USER32.GetWindowRect.argtypes = [wintypes.HWND, ctypes.POINTER(_RECT)]
    _USER32.GetWindowRect.restype = wintypes.BOOL
    _USER32.GetWindowDC.argtypes = [wintypes.HWND]
    _USER32.GetWindowDC.restype = wintypes.HDC
    _USER32.ReleaseDC.argtypes = [wintypes.HWND, wintypes.HDC]
    _USER32.PrintWindow.argtypes = [wintypes.HWND, wintypes.HDC, wintypes.UINT]
    _USER32.PrintWindow.restype = wintypes.BOOL
    _USER32.ShowWindow.argtypes = [wintypes.HWND, ctypes.c_int]
    _USER32.GetSystemMetrics.argtypes = [ctypes.c_int]
    _USER32.GetSystemMetrics.restype = ctypes.c_int
    _GDI32.CreateCompatibleDC.argtypes = [wintypes.HDC]
    _GDI32.CreateCompatibleDC.restype = wintypes.HDC
    _GDI32.CreateCompatibleBitmap.argtypes = [wintypes.HDC, ctypes.c_int, ctypes.c_int]
    _GDI32.CreateCompatibleBitmap.restype = wintypes.HBITMAP
    _GDI32.SelectObject.argtypes = [wintypes.HDC, wintypes.HGDIOBJ]
    _GDI32.SelectObject.restype = wintypes.HGDIOBJ
    _GDI32.BitBlt.argtypes = [wintypes.HDC, ctypes.c_int, ctypes.c_int, ctypes.c_int,
                              ctypes.c_int, wintypes.HDC, ctypes.c_int, ctypes.c_int,
                              wintypes.DWORD]
    _GDI32.BitBlt.restype = wintypes.BOOL
    _GDI32.GetDIBits.argtypes = [wintypes.HDC, wintypes.HBITMAP, wintypes.UINT, wintypes.UINT,
                                 ctypes.c_void_p, ctypes.c_void_p, wintypes.UINT]
    _GDI32.GetDIBits.restype = ctypes.c_int
    _GDI32.DeleteObject.argtypes = [wintypes.HGDIOBJ]
    _GDI32.DeleteDC.argtypes = [wintypes.HDC]
    _DWMAPI.DwmGetWindowAttribute.argtypes = [wintypes.HWND, wintypes.DWORD,
                                              ctypes.c_void_p, wintypes.DWORD]
    _DWMAPI.DwmGetWindowAttribute.restype = ctypes.c_long


def enable_dpi_awareness():
    """Make coordinates physical pixels. Best effort: older systems fall back."""
    if not _is_windows():
        return "unsupported"
    try:
        # DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 == -4
        if _USER32.SetProcessDpiAwarenessContext(ctypes.c_void_p(-4)):
            return "per_monitor_v2"
    except Exception:
        pass
    try:
        if ctypes.WinDLL("shcore").SetProcessDpiAwareness(2) == 0:
            return "per_monitor"
    except Exception:
        pass
    try:
        _USER32.SetProcessDPIAware()
        return "system"
    except Exception:
        return "none"


def virtual_screen_bounds():
    """(left, top, width, height) of the virtual desktop, in physical pixels."""
    if not _is_windows():
        raise ValueError("截图仅支持 Windows")
    # SM_XVIRTUALSCREEN/SM_YVIRTUALSCREEN/SM_CXVIRTUALSCREEN/SM_CYVIRTUALSCREEN
    return {
        "left": _USER32.GetSystemMetrics(76),
        "top": _USER32.GetSystemMetrics(77),
        "width": _USER32.GetSystemMetrics(78),
        "height": _USER32.GetSystemMetrics(79),
    }


def _as_int(options, key, required=True):
    if key not in options:
        if required:
            raise ValueError(f"region 模式需要 {key}")
        return None
    value = options[key]
    if isinstance(value, bool) or not isinstance(value, int):
        raise ValueError(f"{key} 必须是整数")
    return value


def normalize_region(options, bounds):
    """Validate a region descriptor. Out-of-bounds is an error, never a silent crop."""
    x = _as_int(options, "x")
    y = _as_int(options, "y")
    width = _as_int(options, "width")
    height = _as_int(options, "height")
    if width <= 0 or height <= 0:
        raise ValueError(f"width/height 必须大于 0，收到 {width}x{height}")
    left, top = bounds["left"], bounds["top"]
    right, bottom = left + bounds["width"], top + bounds["height"]
    if x < left or y < top or x + width > right or y + height > bottom:
        raise ValueError(
            f"区域超出屏幕范围: 请求 x={x} y={y} w={width} h={height}，"
            f"可用范围 x={left}..{right} y={top}..{bottom}")
    return {"left": x, "top": y, "width": width, "height": height}


def _window_title(hwnd):
    length = _USER32.GetWindowTextLengthW(hwnd)
    if length <= 0:
        return ""
    buf = ctypes.create_unicode_buffer(length + 1)
    _USER32.GetWindowTextW(hwnd, buf, length + 1)
    return buf.value


def _window_rect(hwnd):
    rect = _RECT()
    if _USER32.GetWindowRect(hwnd, ctypes.byref(rect)):
        width, height = rect.right - rect.left, rect.bottom - rect.top
        if width > 0 and height > 0:
            return {"left": rect.left, "top": rect.top, "width": width, "height": height}
    # Some handles still report 0x0 through GetWindowRect; DWM knows the real frame.
    rect = _RECT()
    if _DWMAPI.DwmGetWindowAttribute(hwnd, 9, ctypes.byref(rect), ctypes.sizeof(rect)) == 0:
        width, height = rect.right - rect.left, rect.bottom - rect.top
        if width > 0 and height > 0:
            return {"left": rect.left, "top": rect.top, "width": width, "height": height}
    return None


def list_windows():
    """Visible top-level windows: hwnd, title, pid, rect, minimized."""
    if not _is_windows():
        raise ValueError("窗口截图仅支持 Windows")
    windows = []

    def callback(hwnd, _lparam):
        if not _USER32.IsWindowVisible(hwnd):
            return True
        if _USER32.GetWindowLongW(hwnd, -20) & 0x80:  # WS_EX_TOOLWINDOW
            return True
        cloaked = ctypes.c_int(0)
        if _DWMAPI.DwmGetWindowAttribute(hwnd, 14, ctypes.byref(cloaked),
                                         ctypes.sizeof(cloaked)) == 0 and cloaked.value:
            return True  # DWMWA_CLOAKED: virtual-desktop / suspended UWP shells
        title = _window_title(hwnd)
        if not title:
            return True
        rect = _window_rect(hwnd)
        if rect is None:
            return True
        pid = wintypes.DWORD(0)
        _USER32.GetWindowThreadProcessId(hwnd, ctypes.byref(pid))
        windows.append({
            "hwnd": int(hwnd), "title": title, "pid": int(pid.value),
            "rect": rect, "minimized": bool(_USER32.IsIconic(hwnd)),
        })
        return True

    _USER32.EnumWindows(_WNDENUMPROC(callback), 0)
    return windows


def choose_window(windows, title=None, pid=None):
    """Pick the first matching window. pid wins when both are supplied."""
    if not title and pid is None:
        raise ValueError("window 模式需要 title 或 pid")
    if pid is not None:
        matches = [w for w in windows if w["pid"] == pid]
        wanted = f"pid={pid}"
    else:
        needle = str(title).lower()
        matches = [w for w in windows if needle in w["title"].lower()]
        wanted = f'title="{title}"'
    if not matches:
        shown = "、".join(f'"{w["title"]}"' for w in windows[:12]) or "(无可见窗口)"
        raise WindowNotFound(f"没找到匹配窗口: {wanted}。当前可见窗口: {shown}")
    # Prefer a window we can actually print; minimized windows are restored later.
    for win in matches:
        if not win["minimized"]:
            return win
    return matches[0]


def _luminance(rgb):
    if not rgb:
        return 0.0
    return round(sum(rgb) / float(len(rgb)), 2)


def _dib_rgb(hwnd, width, height, use_printwindow):
    """Render the window into a bitmap and return (rgb bytes, method name)."""
    hdc = _USER32.GetWindowDC(hwnd)
    if not hdc:
        raise OSError("GetWindowDC 失败")
    mem = _GDI32.CreateCompatibleDC(hdc)
    bmp = _GDI32.CreateCompatibleBitmap(hdc, width, height)
    old = _GDI32.SelectObject(mem, bmp)
    try:
        method = "printwindow"
        if use_printwindow:
            # PW_RENDERFULLCONTENT=2: required or Chromium/DirectComposition renders black.
            ok = _USER32.PrintWindow(hwnd, mem, 2)
        else:
            ok = False
        if not ok:
            method = "bitblt"
            src_copy, capture_blt = 0x00CC0020, 0x40000000
            ok = _GDI32.BitBlt(mem, 0, 0, width, height, hdc, 0, 0, src_copy | capture_blt)
        if not ok:
            raise OSError("PrintWindow(PW_RENDERFULLCONTENT=2) 与 BitBlt 均失败")

        # GetDIBits requires the bitmap not to be selected into a DC.
        _GDI32.SelectObject(mem, old)
        old = None
        header = _BITMAPINFOHEADER()
        header.biSize = ctypes.sizeof(_BITMAPINFOHEADER)
        header.biWidth = width
        header.biHeight = -height  # negative => top-down rows
        header.biPlanes = 1
        header.biBitCount = 32
        header.biCompression = 0
        buf = ctypes.create_string_buffer(width * height * 4)
        lines = _GDI32.GetDIBits(mem, bmp, 0, height,
                                 ctypes.cast(buf, ctypes.c_void_p),
                                 ctypes.cast(ctypes.byref(header), ctypes.c_void_p), 0)
        if lines != height:
            raise OSError(f"GetDIBits 只复制了 {lines}/{height} 行")
        raw = bytes(buf)
        rgb = bytearray(width * height * 3)
        rgb[0::3] = raw[2::4]  # BGRA -> RGB
        rgb[1::3] = raw[1::4]
        rgb[2::3] = raw[0::4]
        return bytes(rgb), method
    finally:
        if old is not None:
            _GDI32.SelectObject(mem, old)
        _GDI32.DeleteObject(bmp)
        _GDI32.DeleteDC(mem)
        _USER32.ReleaseDC(hwnd, hdc)


def _write_png(rgb, width, height, output):
    import mss.tools

    mss.tools.to_png(rgb, (width, height), output=output)


def capture_monitor(options):
    import mss
    import mss.tools

    monitor = int(options.get("monitor", 0))
    with mss.mss() as screen:
        if not 0 <= monitor < len(screen.monitors):
            raise ValueError(f"monitor must be between 0 and {len(screen.monitors) - 1}")
        shot = screen.grab(screen.monitors[monitor])
        mss.tools.to_png(shot.rgb, shot.size, output=options["output"])
    return {"ok": True, "text": "桌面截图已生成"}


def capture_region(options):
    import mss
    import mss.tools

    region = normalize_region(options, virtual_screen_bounds())
    with mss.mss() as screen:
        shot = screen.grab(region)
        mss.tools.to_png(shot.rgb, shot.size, output=options["output"])
        lum = _luminance(shot.rgb)
    if lum < 0.5:
        raise ValueError(f"区域截图疑似纯黑(亮度均值 {lum:.2f})")
    return {"ok": True, "text": "区域截图已生成", "width": region["width"],
            "height": region["height"], "luminance": lum}


def capture_window(options):
    if not _is_windows():
        raise ValueError("窗口截图仅支持 Windows")
    title = options.get("title")
    pid = options.get("pid")
    if pid is not None:
        if isinstance(pid, bool) or not isinstance(pid, int):
            raise ValueError("pid 必须是整数")
    selected = choose_window(list_windows(), title=title, pid=pid)
    hwnd = selected["hwnd"]
    if selected["minimized"]:
        _USER32.ShowWindow(hwnd, 9)  # SW_RESTORE; PrintWindow cannot render an icon.
        import time

        time.sleep(0.15)
    rect = _window_rect(hwnd)
    if rect is None:
        raise ValueError(f"窗口尺寸为 0x0，无法截图: {selected['title']}")
    width, height = rect["width"], rect["height"]

    rgb, method = _dib_rgb(hwnd, width, height, use_printwindow=True)
    lum = _luminance(rgb)
    if lum < 0.5:
        # PW_RENDERFULLCONTENT can still be black for protected/occluded surfaces.
        alt_rgb, alt_method = _dib_rgb(hwnd, width, height, use_printwindow=False)
        alt_lum = _luminance(alt_rgb)
        if alt_lum > lum:
            rgb, method, lum = alt_rgb, alt_method, alt_lum
    if lum < 0.5:
        raise ValueError(
            f"窗口截图疑似纯黑(亮度均值 {lum:.2f})，已尝试 PrintWindow(PW_RENDERFULLCONTENT=2) "
            f"与 BitBlt；窗口可能被遮挡、最小化或受保护: {selected['title']}")
    _write_png(rgb, width, height, options["output"])
    return {"ok": True, "text": f"窗口截图已生成: {selected['title']}", "width": width,
            "height": height, "luminance": lum, "capture": method,
            "title": selected["title"], "pid": selected["pid"]}


def execute(options):
    mode = options.get("mode", "monitor")
    if mode == "monitor":
        return capture_monitor(options)
    if mode == "region":
        enable_dpi_awareness()
        return capture_region(options)
    if mode == "window":
        enable_dpi_awareness()
        return capture_window(options)
    raise ValueError(f"不支持的截图模式: {mode}（可选 monitor/region/window）")


def main():
    try:
        options = json.load(sys.stdin)
        result = execute(options)
    except Exception as exc:
        result = {"ok": False, "error": str(exc)}
    print(json.dumps(result, ensure_ascii=False))
    return 0 if result.get("ok") else 1


if __name__ == "__main__":
    sys.exit(main())
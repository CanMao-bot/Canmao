#!/usr/bin/env python3
"""Local, display-free tests for scripts/desktop.py.

They never capture a real screen or touch a real window: monitor mode gets a fake
mss module, region/window decisions are pure functions. Real window capture is
verified by the owner on the real box.
"""
import contextlib
import os
import sys
import types
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import desktop  # noqa: E402


class _FakeScreen:
    monitors = [
        {"left": 0, "top": 0, "width": 1920, "height": 1080},
        {"left": 0, "top": 0, "width": 1920, "height": 1080},
    ]

    def grab(self, region):
        width, height = region["width"], region["height"]
        return types.SimpleNamespace(rgb=b"\x10\x20\x30" * (width * height), size=(width, height))


class _FakeMSS:
    def __enter__(self):
        return _FakeScreen()

    def __exit__(self, *exc):
        return False


@contextlib.contextmanager
def fake_mss():
    calls = []

    def to_png(rgb, size, output=None):
        calls.append({"size": size, "output": output})

    module = types.ModuleType("mss")
    module.__path__ = []
    module.mss = lambda: _FakeMSS()
    tools = types.ModuleType("mss.tools")
    tools.to_png = to_png
    module.tools = tools
    saved = {name: sys.modules.get(name) for name in ("mss", "mss.tools")}
    sys.modules["mss"], sys.modules["mss.tools"] = module, tools
    try:
        yield calls
    finally:
        for name, value in saved.items():
            if value is None:
                sys.modules.pop(name, None)
            else:
                sys.modules[name] = value


class MonitorModeTest(unittest.TestCase):
    def test_default_output_is_unchanged(self):
        with fake_mss() as calls:
            result = desktop.execute({"output": "out.png"})
        self.assertEqual(result, {"ok": True, "text": "桌面截图已生成"})
        self.assertEqual(calls, [{"size": (1920, 1080), "output": "out.png"}])

    def test_explicit_monitor_mode_and_bad_index(self):
        with fake_mss():
            self.assertEqual(desktop.execute({"mode": "monitor", "monitor": 1, "output": "x.png"}),
                             {"ok": True, "text": "桌面截图已生成"})
            with self.assertRaises(ValueError) as ctx:
                desktop.execute({"mode": "monitor", "monitor": 2, "output": "x.png"})
        self.assertEqual(str(ctx.exception), "monitor must be between 0 and 1")


class RegionValidationTest(unittest.TestCase):
    bounds = {"left": -1920, "top": 0, "width": 3840, "height": 1080}

    def test_accepts_region_on_secondary_monitor(self):
        got = desktop.normalize_region({"x": -1800, "y": 100, "width": 700, "height": 500},
                                       self.bounds)
        self.assertEqual(got, {"left": -1800, "top": 100, "width": 700, "height": 500})

    def test_rejects_zero_negative_and_non_integer(self):
        for patch, needle in (
            ({"width": 0}, "必须大于 0"),
            ({"height": -5}, "必须大于 0"),
            ({"x": 1.5}, "必须是整数"),
            ({"width": True}, "必须是整数"),
        ):
            options = {"x": 0, "y": 0, "width": 100, "height": 100, **patch}
            with self.assertRaises(ValueError) as ctx:
                desktop.normalize_region(options, self.bounds)
            self.assertIn(needle, str(ctx.exception))

    def test_missing_key_names_the_key(self):
        with self.assertRaises(ValueError) as ctx:
            desktop.normalize_region({"x": 0, "y": 0, "height": 10}, self.bounds)
        self.assertIn("width", str(ctx.exception))

    def test_out_of_bounds_is_an_error_not_a_crop(self):
        for options in (
            {"x": 3000, "y": 0, "width": 100, "height": 100},
            {"x": -2000, "y": 0, "width": 100, "height": 100},
            {"x": 0, "y": 1000, "width": 100, "height": 100},
            {"x": 0, "y": -10, "width": 100, "height": 100},
        ):
            with self.assertRaises(ValueError) as ctx:
                desktop.normalize_region(options, self.bounds)
            self.assertIn("区域超出屏幕范围", str(ctx.exception))
            self.assertIn("可用范围", str(ctx.exception))


def _win(title, pid=1, minimized=False):
    return {"hwnd": pid * 10, "title": title, "pid": pid,
            "rect": {"left": 0, "top": 0, "width": 100, "height": 100},
            "minimized": minimized}


class WindowChoiceTest(unittest.TestCase):
    windows = [_win("微信", 1), _win("Tencent QQ", 2), _win("记事本", 3)]

    def test_title_is_case_insensitive_substring(self):
        self.assertEqual(desktop.choose_window(self.windows, title="qq")["pid"], 2)
        self.assertEqual(desktop.choose_window(self.windows, title="QQ")["pid"], 2)

    def test_pid_wins_when_both_are_given(self):
        self.assertEqual(desktop.choose_window(self.windows, title="微信", pid=3)["pid"], 3)

    def test_missing_window_lists_visible_titles(self):
        with self.assertRaises(desktop.WindowNotFound) as ctx:
            desktop.choose_window(self.windows, title="不存在的窗口")
        message = str(ctx.exception)
        self.assertIn("没找到匹配窗口", message)
        for title in ("微信", "Tencent QQ", "记事本"):
            self.assertIn(f'"{title}"', message)

    def test_requires_title_or_pid(self):
        with self.assertRaises(ValueError) as ctx:
            desktop.choose_window(self.windows)
        self.assertIn("title 或 pid", str(ctx.exception))

    def test_prefers_non_minimized_match(self):
        windows = [_win("QQ", 1, minimized=True), _win("QQ", 2)]
        self.assertFalse(desktop.choose_window(windows, title="QQ")["minimized"])


class DispatchTest(unittest.TestCase):
    def test_unknown_mode_is_explicit(self):
        with self.assertRaises(ValueError) as ctx:
            desktop.execute({"mode": "fullscreen"})
        self.assertIn("不支持的截图模式: fullscreen", str(ctx.exception))

    def test_luminance_is_reported_as_evidence(self):
        self.assertEqual(desktop._luminance(b"\x00" * 30), 0.0)
        self.assertEqual(desktop._luminance(bytes([10, 20, 30])), 20.0)


if __name__ == "__main__":
    unittest.main()
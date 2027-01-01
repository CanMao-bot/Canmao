#!/usr/bin/env python3
"""Local tests for scripts/browser.py.

No browser is started: _launch_local is exercised with a fake `p` object, and
run() gets a fake `playwright.sync_api` module. This only checks the fallback
order, error aggregation and that existing validations still run before launch.
"""
import contextlib
import os
import sys
import types
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import browser  # noqa: E402


class FakeLocator:
    def inner_text(self):
        return "body text"


class FakePage:
    def __init__(self):
        self.url = "https://example.com/"
        self.waits = []
        self.gotoed = []

    def title(self):
        return "Example"

    def locator(self, selector):
        return FakeLocator()

    def set_default_timeout(self, ms):
        pass

    def goto(self, url, **kwargs):
        self.gotoed.append(url)

    def wait_for_timeout(self, ms):
        self.waits.append(ms)


class FakeBrowser:
    def __init__(self):
        self.page = FakePage()
        self.closed = False

    def new_page(self, **kwargs):
        return self.page

    def close(self):
        self.closed = True


class FakeChromium:
    def __init__(self, outcomes):
        self.outcomes = list(outcomes)
        self.calls = []

    def launch(self, **kwargs):
        self.calls.append(kwargs)
        outcome = self.outcomes.pop(0)
        if isinstance(outcome, Exception):
            raise outcome
        return outcome


class FakeP:
    def __init__(self, outcomes):
        self.chromium = FakeChromium(outcomes)


@contextlib.contextmanager
def fake_playwright(p):
    pkg = types.ModuleType("playwright")
    pkg.__path__ = []
    api = types.ModuleType("playwright.sync_api")

    class Context:
        def __enter__(self):
            return p

        def __exit__(self, *exc):
            return False

    api.sync_playwright = lambda: Context()
    saved = {name: sys.modules.get(name) for name in ("playwright", "playwright.sync_api")}
    sys.modules["playwright"], sys.modules["playwright.sync_api"] = pkg, api
    try:
        yield
    finally:
        for name, value in saved.items():
            if value is None:
                sys.modules.pop(name, None)
            else:
                sys.modules[name] = value


class LaunchFallbackTest(unittest.TestCase):
    def test_order_and_error_aggregation(self):
        p = FakeP([RuntimeError("chrome boom\nstack"), RuntimeError("edge boom"),
                   RuntimeError("chromium boom")])
        with self.assertRaises(RuntimeError) as ctx:
            browser._launch_local(p, {"headless": True})
        message = str(ctx.exception)
        for part in ("chrome: chrome boom", "msedge: edge boom", "chromium: chromium boom"):
            self.assertIn(part, message)
        self.assertEqual([c.get("channel") for c in p.chromium.calls],
                         ["chrome", "msedge", None])
        self.assertTrue(all(c["headless"] for c in p.chromium.calls))

    def test_stops_at_first_success(self):
        sentinel = object()
        p = FakeP([RuntimeError("no chrome"), sentinel])
        got, kernel = browser._launch_local(p, {"headless": True})
        self.assertIs(got, sentinel)
        self.assertEqual(kernel, "msedge")
        self.assertEqual(len(p.chromium.calls), 2)


class RunProtocolTest(unittest.TestCase):
    def test_reports_kernel_and_clamps_wait(self):
        fake_browser = FakeBrowser()
        p = FakeP([fake_browser])
        with fake_playwright(p):
            result = browser.run({"action": "open", "url": "https://example.com",
                                  "wait_ms": 99999})
        self.assertTrue(result["ok"])
        self.assertEqual(result["kernel"], "chrome")
        self.assertTrue(result["text"].startswith("标题: Example"))
        self.assertEqual(fake_browser.page.waits, [10000])
        self.assertEqual(fake_browser.page.gotoed, ["https://example.com"])
        self.assertTrue(fake_browser.closed)

    def test_rejects_non_http_before_launch(self):
        p = FakeP([])
        with fake_playwright(p):
            with self.assertRaises(ValueError) as ctx:
                browser.run({"action": "open", "url": "file:///etc/passwd"})
        self.assertIn("only http/https", str(ctx.exception))
        self.assertEqual(p.chromium.calls, [])

    def test_steps_limit_is_unchanged(self):
        p = FakeP([])
        with fake_playwright(p):
            with self.assertRaises(ValueError) as ctx:
                browser.run({"action": "open", "url": "https://example.com",
                             "steps": [{"action": "wait"}] * 21})
        self.assertIn("at most 20", str(ctx.exception))
        self.assertEqual(p.chromium.calls, [])

    def test_proxy_still_passed_to_launch(self):
        fake_browser = FakeBrowser()
        p = FakeP([fake_browser])
        with fake_playwright(p):
            browser.run({"action": "open", "url": "https://example.com",
                         "proxy": "http://us%40er:p%40ss@127.0.0.1:7890"})
        proxy = p.chromium.calls[0]["proxy"]
        self.assertEqual(proxy["server"], "http://127.0.0.1:7890")
        self.assertEqual(proxy["username"], "us@er")
        self.assertEqual(proxy["password"], "p@ss")


if __name__ == "__main__":
    unittest.main()
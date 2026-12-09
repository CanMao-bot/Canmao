#!/usr/bin/env python3
"""Playwright browser worker. Receive JSON options on stdin with --json.

Launch policy: reuse the system Chrome/Edge first (channel=chrome -> msedge ->
bundled chromium). `.local-browsers` is not needed when either browser is
installed, so a fresh box does not have to download ~120MB. Only when all three
fail does `playwright install chromium` become necessary. The success payload
carries `kernel` so callers can tell which one was used.
"""
import json
import sys
from urllib.parse import urlparse, unquote

def extract_text(page):
    return f"标题: {page.title()}\nURL: {page.url}\n\n{page.locator('body').inner_text()[:8000]}"


def _launch_local(p, launch):
    """优先复用系统已装的 Chrome/Edge，避免下载 ~120MB chromium。
    三者都起不来才抛错，错误里带上各自的失败原因首行。"""
    attempts = []
    for label, kwargs in (("chrome", {"channel": "chrome"}),
                          ("msedge", {"channel": "msedge"}),
                          ("chromium", {})):
        try:
            return p.chromium.launch(**{**launch, **kwargs}), label
        except Exception as exc:
            attempts.append("%s: %s" % (label, str(exc).splitlines()[0][:160]))
    raise RuntimeError("no usable chromium kernel -> " + " | ".join(attempts))


def run(options):
    from playwright.sync_api import sync_playwright

    action = options.get("action", "open")
    if action not in ("open", "screenshot", "exec"):
        raise ValueError("unsupported browser action")
    parsed = urlparse(options.get("url", ""))
    if parsed.scheme not in ("http", "https") or not parsed.netloc:
        raise ValueError("only http/https URLs are supported")
    steps = options.get("steps", [])
    if not isinstance(steps, list) or len(steps) > 20:
        raise ValueError("steps must be a list of at most 20 actions")
    wait_ms = max(0, min(int(options.get("wait_ms", 1500)), 10000))
    launch = {"headless": True, "args": ["--no-sandbox", "--disable-dev-shm-usage"]}
    proxy = options.get("proxy", "")
    if proxy:
        parsed_proxy = urlparse(proxy)
        if not parsed_proxy.hostname or not parsed_proxy.port:
            raise ValueError("invalid web proxy")
        host = parsed_proxy.hostname
        if ":" in host:
            host = f"[{host}]"
        launch["proxy"] = {"server": f"{parsed_proxy.scheme}://{host}:{parsed_proxy.port}"}
        if parsed_proxy.username:
            launch["proxy"].update(username=unquote(parsed_proxy.username), password=unquote(parsed_proxy.password or ""))
    with sync_playwright() as p:
        browser, used = _launch_local(p, launch)
        try:
            page = browser.new_page(viewport={"width": 1440, "height": 900}, device_scale_factor=1)
            page.set_default_timeout(10000)
            page.goto(options["url"], wait_until="domcontentloaded", timeout=30000)
            page.wait_for_timeout(wait_ms)
            for step in steps:
                kind, selector, value = step["action"], step.get("selector", ""), step.get("value", "")
                if kind == "click":
                    page.locator(selector).click()
                elif kind == "fill":
                    page.locator(selector).fill(value)
                elif kind == "press":
                    page.locator(selector).press(value)
                elif kind == "wait":
                    if selector:
                        page.locator(selector).wait_for(state="visible")
                    else:
                        page.wait_for_timeout(max(0, min(int(value or 1000), 10000)))
                elif kind == "scroll":
                    page.mouse.wheel(0, max(-10000, min(int(value or 800), 10000)))
                else:
                    raise ValueError(f"unsupported step: {kind}")
            if action == "screenshot":
                page.screenshot(path=options["output"], full_page=options.get("full_page", True), timeout=15000)
                text = f"网页截图已生成: {page.title()}"
            elif action == "exec":
                if not options.get("extra", "").strip():
                    raise ValueError("exec requires JavaScript in extra")
                text = json.dumps(page.evaluate(options["extra"]), ensure_ascii=False)[:8000]
            else:
                text = extract_text(page)
            return {"ok": True, "text": text, "kernel": used}
        finally:
            browser.close()


def main():
    try:
        if len(sys.argv) > 1 and sys.argv[1] == "--json":
            options = json.load(sys.stdin)
        else:
            # Retain the old CLI for manual diagnostics.
            options = {"action": sys.argv[1], "url": sys.argv[2]}
            if len(sys.argv) > 3:
                field = {"screenshot": "output", "exec": "extra"}.get(options["action"], "wait_ms")
                options[field] = sys.argv[3]
        result = run(options)
    except Exception as exc:
        result = {"ok": False, "error": str(exc)}
    print(json.dumps(result, ensure_ascii=False))
    return 0 if result.get("ok") else 1


if __name__ == "__main__":
    sys.exit(main())

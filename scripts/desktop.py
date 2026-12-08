#!/usr/bin/env python3
"""Capture the interactive desktop using mss, without displaying a window."""
import json
import sys


def main():
    try:
        import mss
        import mss.tools

        options = json.load(sys.stdin)
        monitor = int(options.get("monitor", 0))
        with mss.mss() as screen:
            if not 0 <= monitor < len(screen.monitors):
                raise ValueError(f"monitor must be between 0 and {len(screen.monitors) - 1}")
            shot = screen.grab(screen.monitors[monitor])
            mss.tools.to_png(shot.rgb, shot.size, output=options["output"])
        result = {"ok": True, "text": "桌面截图已生成"}
    except Exception as exc:
        result = {"ok": False, "error": str(exc)}
    print(json.dumps(result, ensure_ascii=False))
    return 0 if result.get("ok") else 1


if __name__ == "__main__":
    sys.exit(main())

#!/usr/bin/env python3
"""Box-side Android tool: CLI for sandbox_exec, stdio MCP for agents that attach.

Decision stays outside the box. This process never constructs an Agent or
calls a model. Device I/O is ADB (tap, swipe, type, dump).
"""

from __future__ import annotations

import argparse
import asyncio
import importlib.util
import json
import os
import sys
from pathlib import Path

FORBIDDEN_MODULES = (
    "langchain",
    "langchain_core",
    "langchain_community",
    "langchain_openai",
    "langchain_google_genai",
    "langchain_google_vertexai",
    "langchain_anthropic",
    "langgraph",
    "google.genai",
    "google.generativeai",
    "openai",
    "anthropic",
    "litellm",
    "cv2",
)

FORBIDDEN_PACKAGES = FORBIDDEN_MODULES + (
    "mcp_server",
    "artemis.sdk",
    "artemis.llm",
    "artemis.agents",
)

EXPECTED_TOOLS = [
    "tap",
    "long_press_on",
    "swipe",
    "back",
    "launch_app",
    "stop_app",
    "open_link",
    "focus_and_input_text",
    "focus_and_clear_text",
    "erase_one_char",
    "press_key",
    "take_screenshot",
    "get_ui_hierarchy",
]


def _spec_present(name: str) -> bool:
    try:
        spec = importlib.util.find_spec(name)
    except (ModuleNotFoundError, ValueError):
        return False
    return spec is not None


def _assert_no_models() -> None:
    loaded = [name for name in FORBIDDEN_MODULES if name in sys.modules]
    if loaded:
        raise SystemExit(f"AI modules loaded in the box process: {loaded}")
    installed = [name for name in FORBIDDEN_PACKAGES if _spec_present(name)]
    if installed:
        raise SystemExit(f"AI / agent packages present in the box image: {installed}")


async def _list_mcp_tools() -> list[str]:
    from artemis.mcp import adb_server

    tools = await adb_server.mcp.list_tools()
    return sorted(t.name for t in tools)


def cmd_mcp() -> None:
    from artemis.mcp.adb_server import configure_stdio_mode, mcp
    from artemis.runtime.awake_service import shutdown_awake_service, start_awake_service

    _assert_no_models()
    configure_stdio_mode()
    start_awake_service()
    try:
        mcp.run(transport="stdio")
    finally:
        shutdown_awake_service()


def cmd_doctor() -> None:
    from importlib.metadata import PackageNotFoundError, version

    names = asyncio.run(_list_mcp_tools())
    _assert_no_models()
    missing = [t for t in EXPECTED_TOOLS if t not in names]
    extra = [t for t in names if t not in EXPECTED_TOOLS]
    if missing or extra:
        raise SystemExit(f"tool list mismatch missing={missing} extra={extra} got={names}")
    try:
        mcp_ver = version("mcp")
    except PackageNotFoundError:
        mcp_ver = ""
    if not mcp_ver.startswith("1."):
        raise SystemExit(f"mcp {mcp_ver!r} is not 1.x; FastMCP lives in mcp>=1.26,<2")
    print(
        json.dumps(
            {
                "ok": True,
                "tools": names,
                "python": sys.executable,
                "mcp": mcp_ver,
                "forbidden_loaded": [n for n in FORBIDDEN_MODULES if n in sys.modules],
                "forbidden_installed": [n for n in FORBIDDEN_PACKAGES if _spec_present(n)],
            },
            indent=2,
        )
    )


async def _run_tool(name: str, **kwargs) -> str:
    from artemis.mcp import adb_server

    fn = getattr(adb_server, name)
    return await fn(ctx=None, **kwargs)


def cmd_call(args: argparse.Namespace) -> None:
    action = args.action
    if action == "tap":
        out = asyncio.run(
            _run_tool(
                "tap",
                coordinates=[args.x, args.y],
                times=args.times,
                delay_ms=args.delay_ms,
            )
        )
    elif action == "long-press":
        out = asyncio.run(
            _run_tool("long_press_on", coordinates=[args.x, args.y], duration=args.duration)
        )
    elif action == "swipe":
        out = asyncio.run(
            _run_tool(
                "swipe",
                coordinates=[args.x1, args.y1, args.x2, args.y2],
                duration=args.duration,
            )
        )
    elif action == "back":
        out = asyncio.run(_run_tool("back"))
    elif action == "launch":
        out = asyncio.run(_run_tool("launch_app", package_name=args.package))
    elif action == "stop":
        out = asyncio.run(_run_tool("stop_app", package_name=args.package))
    elif action == "open":
        out = asyncio.run(_run_tool("open_link", url=args.url))
    elif action == "type":
        out = asyncio.run(
            _run_tool(
                "focus_and_input_text",
                coordinates=[args.x, args.y],
                text=args.text,
                clear_before_input=args.clear,
            )
        )
    elif action == "clear-text":
        out = asyncio.run(_run_tool("focus_and_clear_text", coordinates=[args.x, args.y]))
    elif action == "erase":
        out = asyncio.run(_run_tool("erase_one_char"))
    elif action == "key":
        out = asyncio.run(_run_tool("press_key", keycode=args.keycode))
    elif action == "screenshot":
        out = asyncio.run(_run_tool("take_screenshot"))
        if args.out:
            import base64

            Path(args.out).write_bytes(base64.b64decode(out))
            print(args.out)
            return
    elif action == "hierarchy":
        out = asyncio.run(_run_tool("get_ui_hierarchy"))
        if args.out:
            Path(args.out).write_text(out, encoding="utf-8")
            print(args.out)
            return
        print(out)
        return
    else:
        raise SystemExit(f"unknown action {action}")
    print(out)


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="artemis-adb",
        description="Deterministic Android ADB tools. No model. Device via adb (sandbox_device).",
    )
    sub = p.add_subparsers(dest="cmd", required=True)

    sub.add_parser("mcp", help="stdio MCP server (Android_ADB_Controller, 13 tools)")
    sub.add_parser("doctor", help="list tools and refuse if any model SDK was imported")
    sub.add_parser("tools", help="print the 13 tool names")

    t = sub.add_parser("tap")
    t.add_argument("x", type=int)
    t.add_argument("y", type=int)
    t.add_argument("--times", type=int, default=1)
    t.add_argument("--delay-ms", dest="delay_ms", type=int, default=100)
    t.set_defaults(action="tap")

    lp = sub.add_parser("long-press")
    lp.add_argument("x", type=int)
    lp.add_argument("y", type=int)
    lp.add_argument("--duration", type=int, default=1000)
    lp.set_defaults(action="long-press")

    sw = sub.add_parser("swipe")
    sw.add_argument("x1", type=int)
    sw.add_argument("y1", type=int)
    sw.add_argument("x2", type=int)
    sw.add_argument("y2", type=int)
    sw.add_argument("--duration", type=int, default=400)
    sw.set_defaults(action="swipe")

    sub.add_parser("back").set_defaults(action="back")

    la = sub.add_parser("launch")
    la.add_argument("package")
    la.set_defaults(action="launch")

    st = sub.add_parser("stop")
    st.add_argument("package")
    st.set_defaults(action="stop")

    op = sub.add_parser("open")
    op.add_argument("url")
    op.set_defaults(action="open")

    ty = sub.add_parser("type")
    ty.add_argument("x", type=int)
    ty.add_argument("y", type=int)
    ty.add_argument("text")
    ty.add_argument("--clear", action="store_true")
    ty.set_defaults(action="type")

    cl = sub.add_parser("clear-text")
    cl.add_argument("x", type=int)
    cl.add_argument("y", type=int)
    cl.set_defaults(action="clear-text")

    sub.add_parser("erase").set_defaults(action="erase")

    ky = sub.add_parser("key")
    ky.add_argument("keycode")
    ky.set_defaults(action="key")

    sc = sub.add_parser("screenshot")
    sc.add_argument("--out")
    sc.set_defaults(action="screenshot")

    hi = sub.add_parser("hierarchy", help="dump visible UI elements as a JSON array")
    hi.add_argument("--out", help="write the JSON array here (e.g. /work/ui.json); tap the center of an element's parsed_bounds")
    hi.set_defaults(action="hierarchy")
    return p


def main() -> None:
    os.environ.setdefault("PYTHONUNBUFFERED", "1")
    parser = build_parser()
    args = parser.parse_args()
    if args.cmd == "mcp":
        cmd_mcp()
        return
    if args.cmd == "doctor":
        cmd_doctor()
        return
    if args.cmd == "tools":
        print("\n".join(EXPECTED_TOOLS))
        return
    cmd_call(args)
    _assert_no_models()


if __name__ == "__main__":
    main()

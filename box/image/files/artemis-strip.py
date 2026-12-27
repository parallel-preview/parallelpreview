#!/usr/bin/env python3
"""Turn a google/artemis checkout into the box tool layer: no agent, no model SDK.

Run after clone, before the venv import check. Idempotent. The checkout is
owned by the image; we do not keep a fork.
"""

from __future__ import annotations

import sys
from pathlib import Path

ROOT = Path(sys.argv[1] if len(sys.argv) > 1 else "/opt/artemis")

DELETE_DIRS = [
    ".git",
    "apps",
    "docs",
    "mcp_server",
    "packages",
    "playground",
    "scripts",
    "tests",
    "config",
    "artemis/agents",
    "artemis/config/core",
    "artemis/core",
    "artemis/graph",
    "artemis/interfaces",
    "artemis/llm",
    "artemis/memory",
    "artemis/sdk",
    "artemis/services",
    "artemis/telemetry",
    "artemis/tools",
]

DELETE_FILES = [
    "artemis/__main__.py",
    "artemis/config/agent.py",
    "artemis/config/llm.py",
    "artemis/config/output.py",
    "artemis/main.py",
    "artemis/mcp/action_executor.py",
    "artemis/mcp/action_names.py",
    "artemis/mcp/action_session.py",
    "artemis/mcp/action_specs.py",
    "artemis/mcp/action_server.py",
    "artemis/mcp/observation.py",
    "artemis/mcp/xml_search_server.py",
    "Dockerfile",
    "Makefile",
    "pyproject.toml",
    "setup.py",
    "start.sh",
    "start.bat",
    "uv.lock",
]

ADB_MAIN_OLD = """if __name__ == "__main__":
    from artemis.runtime import shutdown_awake_service, start_awake_service
"""
ADB_MAIN_NEW = """if __name__ == "__main__":
    from artemis.runtime.awake_service import shutdown_awake_service, start_awake_service
"""

TRACE_IMPORT_OLD = "from artemis.data_engine.trace import TraceSpan\n"
TRACE_IMPORT_NEW = """class TraceSpan:
    def __init__(self, *args, **kwargs):
        self.payload = None

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

"""

INIT_PY = '''"""Box tool layer. Agent / LLM packages are not shipped in this image."""

from artemis._version import __version__

__all__ = ["__version__"]
'''

MCP_INIT_PY = '''"""ADB controller MCP only. The IDE agent server (mcp_server) is not in this image."""
'''

CONFIG_INIT_PY = '''"""Settings and paths only. LLM / agent config is not imported here."""

from pydantic import BaseModel, ConfigDict

from artemis.config.settings import Settings, settings


class ExplorerConfig(BaseModel):
    """Shape-only stand-in; the real class lives in the stripped agent config."""

    model_config = ConfigDict(extra="allow")
    default_version: str = "flash"
    flash_mode: str = "flash"
    pro_mode: str = "pro"
    caching: bool | None = None


class LLMConfig(BaseModel):
    model_config = ConfigDict(extra="allow")


class OutputterConfig(BaseModel):
    model_config = ConfigDict(extra="allow")


__all__ = ["Settings", "settings", "ExplorerConfig", "LLMConfig", "OutputterConfig"]
'''

RUNTIME_INIT_PY = '''"""ADB awake / device pool only. The agent daemon is not imported here."""

from artemis.runtime.adb_endpoint import (
    ADB_ENDPOINT_ID_ENV,
    AdbEndpoint,
    AdbSession,
    AdbTarget,
    InvalidAdbEndpoint,
    current_adb_endpoint,
)
from artemis.runtime.awake_service import (
    ensure_device_awake,
    sanitize_device_state,
    screen_awake_service,
    shutdown_awake_service,
    start_awake_service,
)
from artemis.runtime.device_lock import (
    ConcurrencyMode,
    DeviceBusyError,
    DeviceExecutionLock,
)
from artemis.runtime.device_pool import DevicePool, DeviceStatus, device_pool
from artemis.runtime.process_probe import pid_is_alive

__all__ = [
    "ADB_ENDPOINT_ID_ENV",
    "AdbEndpoint",
    "AdbSession",
    "AdbTarget",
    "ConcurrencyMode",
    "DeviceBusyError",
    "DeviceExecutionLock",
    "DevicePool",
    "DeviceStatus",
    "InvalidAdbEndpoint",
    "current_adb_endpoint",
    "device_pool",
    "ensure_device_awake",
    "pid_is_alive",
    "sanitize_device_state",
    "screen_awake_service",
    "shutdown_awake_service",
    "start_awake_service",
]
'''

VIDEO_STUB = '''"""Video recording is not part of the box tool layer.

take_screenshot / get_ui_hierarchy go through the ADB driver, not this module.
The original file imports OpenCV; we keep a stub so UnifiedMobileController
can still import.
"""

from shutil import which

ANDROID_RECORDING_SEGMENT_SECONDS = 1800
DEFAULT_MAX_DURATION_SECONDS = 900


class RecordingSession:
    pass


class VideoRecordingResult:
    pass


def detect_video_tools_enabled() -> bool:
    return bool(which("scrcpy") and which("ffmpeg"))


def _stripped(*_args, **_kwargs):
    raise RuntimeError("video recording is not in the box ARTEMIS tool layer")


await_scrcpy_first_frame = _stripped
build_scrcpy_record_command = _stripped
cleanup_video_segments = _stripped
concatenate_videos = _stripped
get_android_display_state = _stripped
get_active_session = _stripped
has_active_session = _stripped
normalize_recording_to_mp4 = _stripped
remux_recording_to_mp4 = _stripped
render_timeline_clip = _stripped
remove_active_session = _stripped
set_active_session = _stripped
trim_video = _stripped
write_recording_manifest = _stripped
'''


def _rm(path: Path) -> None:
    if path.is_dir():
        import shutil

        shutil.rmtree(path)
    elif path.is_file():
        path.unlink()


def _replace_once(path: Path, old: str, new: str) -> None:
    text = path.read_text(encoding="utf-8")
    if new.strip() in text and old not in text:
        return
    if old not in text:
        raise SystemExit(f"{path}: expected snippet not found")
    path.write_text(text.replace(old, new, 1), encoding="utf-8")


def main() -> None:
    if not (ROOT / "artemis" / "mcp" / "adb_server.py").is_file():
        raise SystemExit(f"{ROOT} is not an ARTEMIS checkout")

    for rel in DELETE_DIRS:
        _rm(ROOT / rel)
    for rel in DELETE_FILES:
        _rm(ROOT / rel)

    data_engine = ROOT / "artemis" / "data_engine"
    if data_engine.is_dir():
        for p in data_engine.iterdir():
            if p.name not in ("context_vars.py", "__init__.py"):
                _rm(p)
        (data_engine / "__init__.py").write_text("", encoding="utf-8")
        (data_engine / "engine.py").write_text(
            'class DataEngine:\n'
            '    """Stub: the real DataEngine is not in the box tool layer."""\n\n'
            '    async def shutdown(self):\n'
            '        return None\n',
            encoding="utf-8",
        )

    (ROOT / "artemis" / "__init__.py").write_text(INIT_PY, encoding="utf-8")
    (ROOT / "artemis" / "mcp" / "__init__.py").write_text(MCP_INIT_PY, encoding="utf-8")
    (ROOT / "artemis" / "config" / "__init__.py").write_text(CONFIG_INIT_PY, encoding="utf-8")
    (ROOT / "artemis" / "utils" / "video.py").write_text(VIDEO_STUB, encoding="utf-8")
    (ROOT / "artemis" / "runtime" / "__init__.py").write_text(
        RUNTIME_INIT_PY, encoding="utf-8"
    )

    _replace_once(ROOT / "artemis" / "mcp" / "adb_server.py", ADB_MAIN_OLD, ADB_MAIN_NEW)
    _replace_once(
        ROOT / "artemis" / "utils" / "app_launch_utils.py",
        TRACE_IMPORT_OLD,
        TRACE_IMPORT_NEW,
    )
    _replace_once(
        ROOT / "artemis" / "controllers" / "platform_specific_commands_controller.py",
        "        from artemis.runtime import device_pool\n",
        "        from artemis.runtime.device_pool import device_pool\n",
    )

    stamp = ROOT / "BOX_TOOL_LAYER.txt"
    stamp.write_text(
        "ParallelPreview box tool layer\n"
        "Kept: artemis.mcp.adb_server (deterministic ADB MCP) + ADB driver stack.\n"
        "Removed: mcp_server, agents, llm, sdk, graph, tools, langgraph extras.\n"
        "Do not run python -m mcp_server; that module is not installed.\n",
        encoding="utf-8",
    )
    print(f"stripped {ROOT}")


if __name__ == "__main__":
    main()

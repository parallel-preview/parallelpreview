#!/usr/bin/env python3
"""Record the review walkthrough in the box that run_checks.py --keep-box left running, then stop that box.

A real headed Chromium on the box's screen walks through the plugin's five positive test cases with sample data: the first
version handed over, the screen draft, the circled note and the next version used like a real user, the link a teammate
opens without an account, and the wrap-up with sandbox_stop right after the recording. It is labelled as direct MCP
validation.
"""

import argparse
import json
from pathlib import Path

from mcp_client import MCPClient
from run_checks import download


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--key-file", type=Path, required=True)
    parser.add_argument("--endpoint", help="MCP endpoint (default: the one run_checks.py used)")
    parser.add_argument("--keep-box", action="store_true", help="leave the box running after recording")
    args = parser.parse_args()
    root = Path(__file__).resolve().parent
    state_path = root / "output/state.json"
    state = json.loads(state_path.read_text())
    if state.get("stop") or len(state.get("cases", [])) != 5:
        raise SystemExit("Run run_checks.py --keep-box first: all five checks must pass and leave the box running")
    client = MCPClient(args.key_file, args.endpoint or state.get("endpoint"))
    box_id = state["box"]["id"]
    code = (root / "fixture/walkthrough.cjs").read_text()
    links = json.dumps({"share": state["review"]["shareUrl"], "draft": state["draft"]["appUrl"]})
    write = ("python3 - <<'WALKTHROUGH'\nfrom pathlib import Path\nPath('/work/plugin-review/walkthrough.cjs').write_text(" + repr(code) + ")\n"
             "Path('/work/plugin-review/evidence/links.json').write_text(" + repr(links) + ")\nWALKTHROUGH")
    result = client.call("sandbox_exec", {"id": box_id, "cmd": write, "note": "Prepare the walkthrough recording"})
    assert result.get("exitCode") == 0, result
    client.call("sandbox_shot", {"id": box_id, "record": "start"})
    print("Walkthrough recording started", flush=True)
    try:
        result = client.call("sandbox_exec", {"id": box_id, "cwd": "plugin-review", "cmd": "node walkthrough.cjs", "timeoutSec": 240,
                                              "note": "Record the five review cases in a real browser"})
        assert result.get("exitCode") == 0, result
        state["browser_check"] = result
    finally:
        state["recording"] = client.call("sandbox_shot", {"id": box_id, "record": "stop"})
        state_path.write_text(json.dumps(state, indent=2))
        (root / "output/recording-transcript.json").write_text(json.dumps(client.transcript, indent=2))
    url = state["recording"].get("url")
    if not url:
        raise ValueError("No downloadable URL returned for the recording")
    target = root / "output" / "walkthrough.mp4"
    download(url, target)
    print("Downloaded walkthrough.mp4", target.stat().st_size, "bytes", flush=True)
    if not args.keep_box:
        state["stop"] = client.call("sandbox_stop", {"id": box_id})
        state_path.write_text(json.dumps(state, indent=2))
        print("Review box stopped; unsaved work:", json.dumps(state["stop"].get("unsavedWork")), flush=True)


if __name__ == "__main__":
    main()

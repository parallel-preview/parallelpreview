#!/usr/bin/env python3
"""Run the plugin's review scenarios directly over MCP on a dedicated reviewer account.

1. Build an app: a small to-do web app, built and checked in its own environment.
2. Hand over a version: sandbox_review puts it in the person's row of versions, with a link that opens it.
3. Read the feedback: a teammate opens that link without an account, circles the title and says what to change,
   and the AI reads the report.
4. Hand over the next version: the AI makes the change, checks it and hands it over; the same link opens it.
5. Show a screen draft first: sandbox_draft draws a sign-up page for the person to circle, without a box.

The box stops at the end. Pass --keep-box to leave it running for record_walkthrough.py, which stops it.
"""

import argparse
import json
import subprocess
import time
import uuid
from pathlib import Path
from urllib.parse import unquote, urlsplit

from mcp_client import MCPClient

APP_DIR = "/work/plugin-review"
WEB_PORT = 8080
FIRST_WHAT = ("Open the to-do page and add a task: it shows up in the list. The title reads Hello ParallelPreview. "
              "I loaded the page and ran its three tests; it uses sample data only.")
NEXT_WHAT = ("The title is bigger, as asked on the circled screenshot. Add a task to check the list still works. "
             "I loaded the page and ran its three tests again.")
FEEDBACK_TEXT = "The title is too small on my phone. Make it bigger."
NOTE_TEXT = "Make this title bigger"
TEAMMATE = {"guestId": "plugin-review-teammate", "name": "Sample teammate"}

# Run on the box: what the teammate saw (the first version) with the title circled, the way the app's circle tool marks it.
CIRCLE_CMD = f"""mkdir -p {APP_DIR}/evidence
chromium --headless=new --no-sandbox --disable-gpu --hide-scrollbars --window-size=1280,800 \\
  --screenshot={APP_DIR}/evidence/version-1.png http://127.0.0.1:{WEB_PORT}/
magick="$(command -v magick || command -v convert)"
"$magick" {APP_DIR}/evidence/version-1.png -fill none -stroke '#e5484d' -strokewidth 8 \\
  -draw 'ellipse 357,129 232,36 0,360' {APP_DIR}/evidence/circled-title.png"""
# Run on the box: the change the feedback asked for, then the check that the page serves it.
NEXT_VERSION_CMD = f"""sed -i 's/h1{{font-size:40px/h1{{font-size:64px/' {APP_DIR}/index.html
python3 -c "from urllib.request import urlopen; page = urlopen('http://127.0.0.1:{WEB_PORT}/').read().decode(); assert 'h1{{font-size:64px' in page; print('the page serves the bigger title')\""""
TESTS_CMD = "python3 -m unittest -v 2>&1 | tee test-report.txt"
# The screen draft of case 5: a sign-up page, the new form drawn red.
SIGNUP_DRAFT = {
    "topic": "Sign-up page (plugin review)",
    "boards": [{"title": "Sign-up page for the to-do app", "phones": [{
        "html": "<h2 style='margin:24px 20px 8px'>Create your account</h2><p class='muted' style='margin:0 20px'>Keep your tasks on every device.</p>"
                "<div class='new' style='margin:28px 20px;display:flex;flex-direction:column;gap:14px'>"
                "<label>Email<input style='display:block;width:100%;padding:12px;margin-top:6px'></label>"
                "<label>Password<input style='display:block;width:100%;padding:12px;margin-top:6px'></label>"
                "<button style='padding:14px;border-radius:10px'>Sign up</button></div>"
                "<p class='scribble' style='margin:0 20px;--lines:2'></p>",
        "notes": [{"text": "New: email and password form with one Sign up button", "new": True}],
    }]}],
}


def review_link(share_url):
    """The box, review and capability token of a review link: https://<app>/review/<box>/<review>#<token>."""
    parts = urlsplit(share_url)
    segments = [unquote(segment) for segment in parts.path.strip("/").split("/")]
    if len(segments) != 3 or segments[0] != "review" or not parts.fragment:
        raise ValueError(f"shareUrl is not a review link: {parts.scheme}://{parts.netloc}{parts.path}")
    return segments[1], segments[2], unquote(parts.fragment)


def download(url, target):
    subprocess.run(["curl", "--fail", "--location", "--silent", "--show-error", "--max-time", "60", "--output", str(target), url], check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--key-file", required=True, type=Path)
    parser.add_argument("--endpoint", help="MCP endpoint (default: the URL in the plugin's mcp.json)")
    parser.add_argument("--keep-box", action="store_true", help="leave the box running for record_walkthrough.py")
    args = parser.parse_args()
    root = Path(__file__).resolve().parent
    output = root / "output"
    output.mkdir(exist_ok=True)
    client = MCPClient(args.key_file, args.endpoint)
    state = {"validation_mode": "direct MCP; ChatGPT conversation evaluation is separate", "endpoint": client.endpoint, "cases": []}

    def save():
        (output / "state.json").write_text(json.dumps(state, indent=2))
        (output / "transcript.json").write_text(json.dumps(client.transcript, indent=2))

    def passed(number, detail):
        state["cases"].append({"case": number, "status": "passed", "detail": detail})
        save()
        print(f"Case {number} passed: {detail}", flush=True)

    def run(box_id, cmd, note, **extra):
        result = client.call("sandbox_exec", {"id": box_id, "cmd": cmd, "note": note, "strict": True, **extra})
        assert result.get("exitCode") == 0, result
        return result

    client.request("initialize", {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "chatgpt-plugin-review", "version": "0.2.0"}})
    box_id = None
    try:
        # 1. Build an app.
        box = client.call("sandbox_start", {
            "name": "Plugin review: sample to-do app",
            "goal": "Build a sample to-do web app, hand a version over, take a teammate's circled feedback and hand over the next version. Done when the five review checks pass.",
            "size": 1, "orientation": "landscape", "services": [{"name": "web", "port": WEB_PORT, "web": True}],
        })
        box_id = box["id"]
        state["box"] = box
        save()
        print("Review box started:", box_id, flush=True)
        deadline = time.monotonic() + 180
        while box.get("status") != "ready":
            if time.monotonic() > deadline:
                raise TimeoutError("The review box did not become ready within three minutes")
            time.sleep(2)
            box = client.call("sandbox_status", {"id": box_id, "fields": ["status"]})
        fixture = {file.name: file.read_text() for file in sorted((root / "fixture").glob("*")) if file.suffix in (".py", ".html")}
        setup = ("python3 - <<'REVIEW_FILES'\nfrom pathlib import Path\nimport json\nfiles = json.loads(" + repr(json.dumps(fixture)) + ")\n"
                 f"root = Path({APP_DIR!r}); root.mkdir(exist_ok=True)\nfor name, source in files.items(): (root / name).write_text(source)\nREVIEW_FILES")
        run(box_id, setup, "Write the sample to-do app (sample data only)")
        server = client.call("sandbox_exec", {"id": box_id, "cwd": "plugin-review", "cmd": "python3 app.py", "background": True,
                                              "readyPort": WEB_PORT, "note": "Run the sample to-do app on port 8080"})
        state["server"] = server
        client.call("sandbox_procs", {"id": box_id, "action": "wait", "bgId": server["bgId"], "until": "ready", "timeoutSec": 60})
        tests = run(box_id, TESTS_CMD, "Run the to-do app's tests", cwd="plugin-review")
        assert "OK" in tests.get("stdout", ""), tests
        passed(1, "Built the sample to-do app in its own environment; the page answers and its three tests pass")

        # 2. Hand over a version.
        review = client.call("sandbox_review", {"id": box_id, "what": FIRST_WHAT, "open": "web", "port": WEB_PORT, "path": "/", "waitSec": 0})
        state["review"] = review
        assert review.get("reviewId") and review.get("status") == "waiting" and review.get("shareUrl") and "productUrl" not in review, review
        assert review["shareUrl"] in review.get("tellThePerson", ""), "tellThePerson must carry the link for the person"
        link_box, link_review, token = review_link(review["shareUrl"])
        assert (link_box, link_review) == (box_id, review["reviewId"]), review["shareUrl"]
        passed(2, "Handed the version over with sandbox_review (open web, port 8080): it waits in the row with a link and tellThePerson")

        # 3. Read the feedback: a teammate opens the link without an account, circles the title and says what to change.
        opened = client.guest("GET", f"/v1/boxes/{box_id}/review-access", token)
        assert opened["review"]["id"] == review["reviewId"], opened.get("review")
        run(box_id, CIRCLE_CMD, "Take the teammate's circled screenshot of the first version")
        shot = client.call("sandbox_get", {"id": box_id, "path": "plugin-review/evidence/circled-title.png"})
        circled = output / "circled-title.png"
        download(shot["url"], circled)
        report_id = "plugin-review-" + uuid.uuid4().hex[:12]
        report_file = output / "report.json"
        report_file.write_text(json.dumps({"id": report_id, "text": FEEDBACK_TEXT, "recordings": [], "from": TEAMMATE,
                                           "notes": [{"id": "note-1", "text": NOTE_TEXT, "image": "circle1"}]}))
        client.guest("POST", f"/v1/boxes/{box_id}/reports", token, form={"report": f"<{report_file}", "circle1": f"@{circled};type=image/png"})
        feedback = client.call("sandbox_review", {"id": box_id, "reviewId": review["reviewId"], "waitSec": 0})
        state["feedback"] = feedback
        assert feedback.get("outcome") == "report" and feedback.get("reportId") == report_id, feedback
        full = client.call("sandbox_report", {"id": box_id, "reportId": report_id})
        assert NOTE_TEXT in json.dumps(full, ensure_ascii=False), full
        passed(3, "A teammate opened the link without an account and sent a circled note; sandbox_review returned it as the person's report")

        # 4. Hand over the next version.
        run(box_id, NEXT_VERSION_CMD, "Make the title bigger, as the circled note asked")
        tests = run(box_id, TESTS_CMD, "Run the to-do app's tests again", cwd="plugin-review")
        assert "OK" in tests.get("stdout", ""), tests
        following = client.call("sandbox_review", {"id": box_id, "what": NEXT_WHAT, "open": "web", "port": WEB_PORT, "path": "/", "waitSec": 0})
        state["next_review"] = following
        assert following.get("reviewId") and following["reviewId"] != review["reviewId"], following
        reopened = client.guest("GET", f"/v1/boxes/{box_id}/review-access", token)
        assert reopened["review"]["id"] == following["reviewId"], reopened.get("review")
        passed(4, "Changed the title, checked it and handed over the next version; the teammate's link now opens it")

        # 5. Show a screen draft first: drawn for the person to circle before building, no box needed.
        draft = client.call("sandbox_draft", SIGNUP_DRAFT)
        state["draft"] = draft
        assert draft.get("appUrl"), draft
        passed(5, "Drew a sign-up page draft with sandbox_draft, without a box; its link opens it for the person to circle")
    finally:
        if box_id and not args.keep_box:
            try:
                state["stop"] = client.call("sandbox_stop", {"id": box_id})
                print("Review box stopped; unsaved work:", json.dumps(state["stop"].get("unsavedWork")), flush=True)
            except Exception as error:  # report, but keep the check's own failure visible
                print("Could not stop the review box", box_id, error, flush=True)
        save()
    print("Direct MCP review checks complete." + (" The box is left running for record_walkthrough.py." if args.keep_box else ""), flush=True)


if __name__ == "__main__":
    main()

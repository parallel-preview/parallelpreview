"""A stand-in for the AI provider: the Anthropic Messages API and OpenAI's chat completions and transcriptions, with
fixed answers to what ParallelPreview asks. GET /calls tells what was asked, for smoke.mjs."""
import json
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

calls = []


def answer(system, prompt):
    if "You are trying out a product" in system:
        me = "tester" if "Who you are:" in system else "clone"
        if "(none: this is the first screen)" in prompt:
            mark = re.search(r'^(\d+) \S+ "Book', prompt, re.M)
            return me, {"title": "Book the class", "note": "I see one class and tap Book.",
                        "action": {"action": "click", "mark": int(mark.group(1)) if mark else 1},
                        "findings": [{"text": "The Book button is too small to tap."}], "done": False}
        return me, {"title": "Look at what happened", "note": "The button says Booked! and nothing else changed.",
                    "findings": [{"text": "I cannot see which class I booked."}], "done": True}
    if "You tidy up the problems" in system:
        return "merge", {"findings": [{"text": "The Book button is too small to tap.", "from": [1]},
                                      {"text": "I cannot see which class I booked.", "from": [2]}]}
    if "You plan a usability test" in system:
        return "people", {"people": [{"title": f"Tester {n}", "who": "Books classes on the bus.", "goal": "Book a yoga class"} for n in (1, 2, 3)]}
    if "You compare usability findings" in system:
        return "repeat", {"repeated": []}
    if "You have just gone through this version" in system:
        return "verdict", {"findings": [{"step": 1, "text": "Make the Book button bigger."},
                                        {"step": 2, "text": "Show which class was booked."}]}
    if "You collect what shows how this person reviews" in system:
        return "read", {"notes": [{"item": "M1", "part": "catch", "did": "", "saw": "small buttons", "want": "make them bigger",
                                   "quote": "make the buttons bigger"}]}
    if "You keep the list of how one person reviews" in system:
        return "learn", {"lines": [{"line": "", "part": "catch", "text": "wants every button large enough to tap", "remarks": [1]}],
                         "drop": []}
    if "You help the team" in system:
        return "organize", {"findings": [{"text": "The Book button is too small to tap.", "image": "IMG 1"}]}
    return "other", {}


class Provider(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, body):
        raw = json.dumps(body).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        self.reply(calls)

    def do_POST(self):
        raw = self.rfile.read(int(self.headers["Content-Length"]))
        if self.path == "/v1/audio/transcriptions":
            calls.append({"kind": "speech", "bytes": len(raw), "wav": b"RIFF" in raw})
            return self.reply({"text": "Please make the button bigger."})
        body = json.loads(raw)
        if self.path == "/v1/messages":
            system, content = body.get("system", ""), body["messages"][0]["content"]
            images = [c["source"]["type"] == "base64" for c in content if c["type"] == "image"]
        else:
            system = "".join(m["content"] for m in body["messages"] if m["role"] == "system")
            content = body["messages"][-1]["content"]
            images = [c["image_url"]["url"].startswith("data:") for c in content if c["type"] == "image_url"]
        kind, out = answer(system, "".join(c.get("text", "") for c in content))
        calls.append({"kind": kind, "model": body["model"], "images": len(images), "readable": all(images),
                      "knows": "large enough to tap" in system, "shaped": bool(body.get("output_config") or body.get("response_format"))})
        text = json.dumps(out)
        self.reply({"model": body["model"], "content": [{"type": "text", "text": text}],
                    "choices": [{"message": {"content": text}}]})


ThreadingHTTPServer(("", 8000), Provider).serve_forever()

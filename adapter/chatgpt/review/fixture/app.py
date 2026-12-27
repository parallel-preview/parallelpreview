"""A sample-data-only to-do web app for the plugin's public review checks.

index.html is read on every request, so the next version is live as soon as the file changes. /evidence/<name>.png
serves the screenshots the review checks saved next to it (the circled feedback), for the walkthrough recording.
"""

import json
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

ROOT = Path(__file__).resolve().parent
EVIDENCE = re.compile(r"/evidence/([a-z0-9-]+\.png)")


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        evidence = EVIDENCE.fullmatch(self.path)
        if self.path == "/health":
            body, content_type = json.dumps({"status": "ok", "app": "plugin-review"}).encode(), "application/json"
        elif self.path == "/":
            body, content_type = (ROOT / "index.html").read_bytes(), "text/html; charset=utf-8"
        elif evidence and (ROOT / "evidence" / evidence.group(1)).is_file():
            body, content_type = (ROOT / "evidence" / evidence.group(1)).read_bytes(), "image/png"
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(body)


if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()

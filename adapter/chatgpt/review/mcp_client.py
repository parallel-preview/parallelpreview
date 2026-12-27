"""Direct MCP review client. Credentials stay on the host and out of transcripts.

The endpoint defaults to the URL in the plugin's mcp.json, the one the plugin connects to. The same server answers the
REST calls a person's browser makes on a review link at that origin (/v1/...), which the checks use to act as a teammate
who opens the link without an account.
"""

import json
import re
import subprocess
from pathlib import Path
from urllib.parse import urlsplit

PLUGIN_MCP = Path(__file__).resolve().parents[1] / "mcp.json"


def plugin_endpoint():
    servers = json.loads(PLUGIN_MCP.read_text())["mcpServers"]
    if len(servers) != 1:
        raise ValueError("mcp.json must declare exactly one MCP server")
    return next(iter(servers.values()))["url"]


class MCPClient:
    def __init__(self, key_file, endpoint=None):
        matches = re.findall(r"psbx_[A-Za-z0-9_-]+", Path(key_file).read_text())
        if len(matches) != 1:
            raise ValueError("The reviewer key file must contain exactly one API key")
        self._key = matches[0]
        self.endpoint = endpoint or plugin_endpoint()
        parts = urlsplit(self.endpoint)
        self.origin = f"{parts.scheme}://{parts.netloc}"
        self.request_id = 0
        self.transcript = []

    def _curl(self, args, bearer, timeout):
        config = f'header = "Authorization: Bearer {bearer}"\n'
        return subprocess.run(
            ["curl", "--config", "-", "--silent", "--show-error", "--fail-with-body", "--max-time", str(timeout), *args],
            input=config, text=True, capture_output=True,
        )

    def _redact(self, text, *secrets):
        for secret in (self._key, *secrets):
            if secret:
                text = text.replace(secret, "[REDACTED]")
        return text

    def request(self, method, params, timeout=180):
        self.request_id += 1
        body = json.dumps({"jsonrpc": "2.0", "id": self.request_id, "method": method, "params": params})
        proc = self._curl(["-H", "Content-Type: application/json", "-H", "Accept: application/json, text/event-stream",
                           "--data-binary", body, self.endpoint], self._key, timeout)
        try:
            reply = json.loads(proc.stdout)
        except ValueError:
            events = [json.loads(line[5:].strip()) for line in proc.stdout.splitlines() if line.startswith("data:")]
            reply = next((event for event in reversed(events) if "result" in event or "error" in event), {})
        if proc.returncode or "error" in reply or "result" not in reply:
            error = json.dumps(reply) if reply else proc.stderr
            raise RuntimeError(self._redact(error)[:1500])
        return reply["result"]

    def call(self, name, arguments):
        result = self.request("tools/call", {"name": name, "arguments": arguments})
        data = None
        messages = []
        for content in result.get("content", []):
            if content.get("type") == "text":
                messages.append(content["text"])
                try:
                    data = json.loads(content["text"])
                    break
                except ValueError:
                    pass
        if result.get("isError"):
            raise RuntimeError(self._redact("\n".join(messages))[:1500])
        if data is None:
            data = {"messages": messages}
        # Never store image base64 or the credential-bearing HTTP headers.
        self.transcript.append({"tool": name, "arguments": arguments, "result": data})
        return data

    def guest(self, method, path, token, form=None, timeout=120):
        """A REST call made with a review link's own token, the way a person without an account uses the link.

        form maps a multipart field to either a value read from a file ("<path") or a file upload ("@path;type=…").
        """
        args = ["-X", method, "-H", "Accept: application/json"]
        for field, value in (form or {}).items():
            args += ["-F", f"{field}={value}"]
        proc = self._curl([*args, self.origin + path], token, timeout)
        if proc.returncode:
            raise RuntimeError(self._redact(proc.stdout or proc.stderr, token)[:1500])
        data = json.loads(proc.stdout) if proc.stdout.strip() else {}
        self.transcript.append({"rest": f"{method} {path}", "as": "review link, no account", "result": data})
        return data

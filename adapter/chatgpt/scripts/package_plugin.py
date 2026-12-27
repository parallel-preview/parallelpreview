#!/usr/bin/env python3
"""Package only the portable plugin's declared components, never the workspace.

The skill has one source, the adapter's skills/parallelpreview/ (SKILL.md and reference.md): it is copied into the ZIP
next to this package's own skills/parallelpreview/agents/openai.yaml. The same files are also written unpacked to
dist/<name>/, which the workspace marketplace (.agents/plugins/marketplace.json) installs for local testing.
"""

import argparse
import json
import re
import shutil
from pathlib import Path
from zipfile import ZIP_DEFLATED, ZipFile


def main():
    root = Path(__file__).resolve().parents[1]
    skill_source = root.parent / "skills" / "parallelpreview"
    manifest = json.loads((root / "plugin.json").read_text(encoding="utf-8"))
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, help="Destination ZIP path")
    args = parser.parse_args()
    output = (args.output or root / "dist" / f'{manifest["name"]}-{manifest["version"]}.zip').resolve()
    # OpenAI's review blocks a subtitle over 30 characters.
    subtitle = manifest["extensions"]["com.openai"]["interface"]["shortDescription"]
    if len(subtitle) > 30:
        raise ValueError(f"shortDescription is {len(subtitle)} characters; the plugin review allows at most 30: {subtitle!r}")
    # The skill's MCP dependency is the server the plugin connects to: one URL, the one in mcp.json.
    servers = json.loads((root / "mcp.json").read_text(encoding="utf-8"))["mcpServers"]
    agents = (root / "skills" / "parallelpreview" / "agents" / "openai.yaml").read_text(encoding="utf-8")
    dependencies = re.findall(r'^\s*value:\s*"([^"]+)"\s*$', agents, re.MULTILINE)
    if list(servers) != [manifest["name"]] or dependencies != [manifest["name"]]:
        raise ValueError("plugin.json, mcp.json and agents/openai.yaml must name the same MCP server")
    declared = re.findall(r'^\s*url:\s*"([^"]+)"\s*$', agents, re.MULTILINE)
    if len(servers) != 1 or declared != [server["url"] for server in servers.values()]:
        raise ValueError(f"agents/openai.yaml must name the MCP URL in mcp.json: {declared} vs {[s['url'] for s in servers.values()]}")

    # (file on disk, path inside the plugin)
    files = [(root / name, name) for name in ("plugin.json", "mcp.json", "LICENSE")]
    for component in ("skills", "assets"):
        files.extend((path, path.relative_to(root).as_posix()) for path in sorted((root / component).rglob("*")) if path.is_file())
    for name in ("SKILL.md", "reference.md"):
        files.append((skill_source / name, f"skills/parallelpreview/{name}"))

    allowed = (root, skill_source)
    for path, inside in files:
        if path.is_symlink() or not any(path.resolve().is_relative_to(base) for base in allowed):
            raise ValueError(f"Plugin file leaves its source folders: {path}")
        if not path.is_file():
            raise ValueError(f"Missing plugin file: {path}")
        if any(part.startswith(".") for part in Path(inside).parts):
            raise ValueError(f"Unexpected hidden plugin file: {inside}")
    if sorted(inside for _, inside in files) != sorted(set(inside for _, inside in files)):
        raise ValueError("Two plugin files would land on the same path")
    skill = (skill_source / "SKILL.md").read_text(encoding="utf-8")
    if not skill.startswith("---\nname: parallelpreview\n"):
        raise ValueError("The skill's frontmatter must name it parallelpreview")
    if output in [path.resolve() for path, _ in files] or any(output.is_relative_to(root / component) for component in ("skills", "assets")):
        raise ValueError("ZIP output must be outside the packaged components")

    output.parent.mkdir(parents=True, exist_ok=True)
    with ZipFile(output, "w", compression=ZIP_DEFLATED) as archive:
        for path, inside in sorted(files, key=lambda f: f[1]):
            archive.write(path, inside)
    unpacked = output.parent / manifest["name"]
    if unpacked.exists():
        shutil.rmtree(unpacked)
    for path, inside in files:
        target = unpacked / inside
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(path, target)
    print(output)
    print(unpacked)
    print(f"{len(files)} files")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""Openbox pipe menu: the windows on the box display, one item each.

Clicking the empty desktop shows this list (openbox-menu.xml, Root context in
openbox-rc.xml). Minimized windows are listed in parentheses, the way openbox
writes them; choosing an item brings that window back and focuses it.
Nothing else goes in the menu. With no window, or when the display can't be
read, it shows a single "No windows" line that does nothing, rather than an
empty sliver of a menu.
"""

import os
import re
import subprocess
from xml.sax.saxutils import escape, quoteattr

MAX_LABEL = 60
LISTED_TYPES = {"_NET_WM_WINDOW_TYPE_NORMAL", "_NET_WM_WINDOW_TYPE_DIALOG"}
# "NAME(TYPE) = value", or "NAME(WINDOW): window id # 0x..., 0x..." for window lists; "NAME:  not found." is skipped.
PROP_LINE = re.compile(rb"^(\w+)(?:\([^)]*\))?(?: = |: window id # )(.*)$")


def xprop(*args):
    env = dict(os.environ, LC_ALL="C.UTF-8")
    try:
        out = subprocess.run(["xprop", *args], env=env, capture_output=True, timeout=2).stdout
    except (OSError, subprocess.TimeoutExpired):
        return {}
    props = {}
    for line in out.splitlines():
        m = PROP_LINE.match(line)
        if m:
            props[m.group(1).decode()] = m.group(2)
    return props


def unquote(value):
    """xprop prints a string as "..." with \\", \\\\, \\n and \\ooo escapes."""
    m = re.match(rb'^"(.*)"', value)
    if not m:
        return ""
    raw, out, i = m.group(1), bytearray(), 0
    while i < len(raw):
        c = raw[i]
        if c == 0x5C and i + 1 < len(raw):
            nxt = raw[i + 1 : i + 4]
            if re.match(rb"[0-7]{3}", nxt):
                out.append(int(nxt, 8) & 0xFF)
                i += 4
                continue
            out.append({ord("n"): 0x20, ord("t"): 0x20}.get(raw[i + 1], raw[i + 1]))
            i += 2
            continue
        out.append(c)
        i += 1
    return out.decode("utf-8", "replace")


def atoms(value):
    return {a.strip() for a in value.decode(errors="replace").split(",")}


def windows():
    listed = xprop("-root", "_NET_CLIENT_LIST").get("_NET_CLIENT_LIST", b"")
    for wid in re.findall(rb"0x[0-9a-fA-F]+", listed):
        wid = wid.decode()
        p = xprop("-id", wid, "_NET_WM_NAME", "WM_NAME", "_NET_WM_STATE", "_NET_WM_WINDOW_TYPE")
        types = atoms(p.get("_NET_WM_WINDOW_TYPE", b"_NET_WM_WINDOW_TYPE_NORMAL"))
        if not types & LISTED_TYPES:
            continue
        state = atoms(p.get("_NET_WM_STATE", b""))
        hidden = "_NET_WM_STATE_HIDDEN" in state
        if "_NET_WM_STATE_SKIP_TASKBAR" in state and not hidden:
            continue
        title = " ".join((unquote(p.get("_NET_WM_NAME", b"")) or unquote(p.get("WM_NAME", b"")) or wid).split())
        if len(title) > MAX_LABEL:
            title = title[: MAX_LABEL - 1] + "…"
        yield wid, title, hidden


def main():
    print('<openbox_pipe_menu xmlns="http://openbox.org/3.4/menu">')
    found = False
    for wid, title, hidden in windows():
        found = True
        # Openbox reads an underscore in a label as the mnemonic marker; two make a literal one.
        label = title.replace("_", "__")
        if hidden:
            label = f"({label})"
        print(f"  <item label={quoteattr(label)}><action name=\"Execute\">"
              f"<command>{escape(f'xdotool windowactivate {wid}')}</command></action></item>")
    if not found:
        print('  <separator label="No windows"/>')
    print("</openbox_pipe_menu>")


if __name__ == "__main__":
    main()

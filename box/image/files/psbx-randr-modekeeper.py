#!/usr/bin/env python3
"""Keep Xvfb RandR modes alive for boxd's screen changes.

Xvfb removes a custom mode as soon as its creating X client disconnects, even
after xrandr --addmode. This process owns those modes for the box's lifetime.
"""

import ctypes
import os
import socket
import subprocess
import time


DISPLAY = b":99"
SOCKET = "/run/psbx/randr-mode.sock"


class ModeInfo(ctypes.Structure):
    _fields_ = [
        ("id", ctypes.c_ulong),
        ("width", ctypes.c_uint),
        ("height", ctypes.c_uint),
        ("dotClock", ctypes.c_ulong),
        ("hSyncStart", ctypes.c_uint),
        ("hSyncEnd", ctypes.c_uint),
        ("hTotal", ctypes.c_uint),
        ("hSkew", ctypes.c_uint),
        ("vSyncStart", ctypes.c_uint),
        ("vSyncEnd", ctypes.c_uint),
        ("vTotal", ctypes.c_uint),
        ("name", ctypes.c_char_p),
        ("nameLength", ctypes.c_uint),
        ("modeFlags", ctypes.c_ulong),
    ]


class ScreenResources(ctypes.Structure):
    _fields_ = [
        ("timestamp", ctypes.c_ulong),
        ("configTimestamp", ctypes.c_ulong),
        ("ncrtc", ctypes.c_int),
        ("crtcs", ctypes.POINTER(ctypes.c_ulong)),
        ("noutput", ctypes.c_int),
        ("outputs", ctypes.POINTER(ctypes.c_ulong)),
        ("nmode", ctypes.c_int),
        ("modes", ctypes.POINTER(ModeInfo)),
    ]


x11 = ctypes.CDLL("libX11.so.6")
randr = ctypes.CDLL("libXrandr.so.2")
x11.XOpenDisplay.argtypes = [ctypes.c_char_p]
x11.XOpenDisplay.restype = ctypes.c_void_p
x11.XDefaultScreen.argtypes = [ctypes.c_void_p]
x11.XDefaultScreen.restype = ctypes.c_int
x11.XRootWindow.argtypes = [ctypes.c_void_p, ctypes.c_int]
x11.XRootWindow.restype = ctypes.c_ulong
x11.XSync.argtypes = [ctypes.c_void_p, ctypes.c_int]
x11.XSync.restype = ctypes.c_int
randr.XRRGetScreenResourcesCurrent.argtypes = [ctypes.c_void_p, ctypes.c_ulong]
randr.XRRGetScreenResourcesCurrent.restype = ctypes.POINTER(ScreenResources)
randr.XRRFreeScreenResources.argtypes = [ctypes.POINTER(ScreenResources)]
randr.XRRFreeScreenResources.restype = None
randr.XRRCreateMode.argtypes = [ctypes.c_void_p, ctypes.c_ulong, ctypes.POINTER(ModeInfo)]
randr.XRRCreateMode.restype = ctypes.c_ulong
randr.XRRAddOutputMode.argtypes = [ctypes.c_void_p, ctypes.c_ulong, ctypes.c_ulong]


def open_display():
    for _ in range(100):
        display = x11.XOpenDisplay(DISPLAY)
        if display:
            return display
        time.sleep(0.1)
    raise RuntimeError("Xvfb :99 did not become ready")


def output_id(display, root):
    resources = randr.XRRGetScreenResourcesCurrent(display, root)
    if not resources or resources.contents.noutput < 1:
        raise RuntimeError("Xvfb has no RandR output")
    output = resources.contents.outputs[0]
    randr.XRRFreeScreenResources(resources)
    return output


def add_mode(display, root, output, width, height):
    name = f"{width}x{height}".encode("ascii")
    # Xvfb's built-in mode also has zero timings and a zero clock.
    mode = ModeInfo(0, width, height, 0, 0, 0, 0, 0, 0, 0, 0, name, len(name), 0)
    mode_id = randr.XRRCreateMode(display, root, ctypes.byref(mode))
    if not mode_id:
        raise RuntimeError(f"XRRCreateMode failed for {name.decode()}")
    randr.XRRAddOutputMode(display, output, mode_id)
    x11.XSync(display, 0)
    query = subprocess.check_output(["xrandr", "-q"], env={**os.environ, "DISPLAY": DISPLAY.decode()}, text=True)
    if not any(line.lstrip().startswith(name.decode() + " ") for line in query.splitlines()):
        raise RuntimeError(f"Xvfb did not retain {name.decode()}")


def main():
    display = open_display()
    root = x11.XRootWindow(display, x11.XDefaultScreen(display))
    output = output_id(display, root)
    known = set()
    for size in ((1280, 800), (390, 844)):
        add_mode(display, root, output, *size)
        known.add(size)
    os.makedirs(os.path.dirname(SOCKET), exist_ok=True)
    if os.path.exists(SOCKET):
        os.unlink(SOCKET)
    with socket.socket(socket.AF_UNIX) as server:
        server.bind(SOCKET)
        os.chmod(SOCKET, 0o600)
        server.listen(8)
        while True:
            with server.accept()[0] as client:
                try:
                    width, height = map(int, client.makefile("rb").readline(100).decode("ascii").split())
                    if not (1 <= width <= 1280 and 1 <= height <= 1280):
                        raise ValueError("invalid screen size")
                    if (width, height) not in known:
                        add_mode(display, root, output, width, height)
                        known.add((width, height))
                    client.sendall(b"ok\n")
                except (ValueError, RuntimeError) as exc:
                    client.sendall(f"error: {exc}\n".encode("utf-8"))


if __name__ == "__main__":
    main()

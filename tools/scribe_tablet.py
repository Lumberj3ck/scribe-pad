#!/usr/bin/env python3
"""Use the Kindle Scribe as a Linux pen tablet.

Receives pen events from the scribe-padd daemon on the Kindle (TCP, default) or
from `cat /dev/input/eventN` over SSH, and replays them into a virtual tablet
created with /dev/uinput. libinput / KWin see a real pen tablet, so browsers
(Excalidraw) get pointerType "pen" with pressure + tilt.
Map it to a screen / set orientation in System Settings -> Drawing Tablet.

    python3 tools/scribe_tablet.py -v                        # daemon must be running (make start)
    python3 tools/scribe_tablet.py --grab-pen                # Kindle UI ignores the pen
    SSHPASS=kindle python3 tools/scribe_tablet.py --transport ssh

Stdlib only. Host must be 64-bit Linux with rw access to /dev/uinput.
"""
import argparse
import fcntl
import json
import os
import re
import shutil
import socket
import struct
import subprocess
import sys
import time

# --- linux/input-event-codes.h ---
EV_SYN, EV_KEY, EV_ABS = 0x00, 0x01, 0x03
SYN_REPORT = 0
BTN_TOOL_PEN, BTN_TOOL_RUBBER, BTN_TOUCH, BTN_STYLUS, BTN_STYLUS2 = 0x140, 0x141, 0x14A, 0x14B, 0x14C
ABS_X, ABS_Y, ABS_PRESSURE, ABS_DISTANCE, ABS_TILT_X, ABS_TILT_Y = 0x00, 0x01, 0x18, 0x19, 0x1A, 0x1B
BUS_VIRTUAL = 0x06

# --- linux/uinput.h ioctls ---
UI_DEV_CREATE = 0x5501
UI_DEV_DESTROY = 0x5502
UI_DEV_SETUP = 0x405C5503      # _IOW('U', 3, struct uinput_setup)      (92 bytes)
UI_ABS_SETUP = 0x401C5504      # _IOW('U', 4, struct uinput_abs_setup)  (28 bytes)
UI_SET_EVBIT = 0x40045564
UI_SET_KEYBIT = 0x40045565
UI_SET_ABSBIT = 0x40045567

KINDLE_EVENT = struct.Struct("<IIHHi")   # 32-bit Kindle userspace: 16 bytes
HOST_EVENT = struct.Struct("<qqHHi")     # 64-bit host: 24 bytes
TCP_RECORD = struct.Struct("<BxHHxxi")   # scribe-padd record: dev, type, code, value (12 bytes)
DEV_PEN, DEV_TOUCH = 0, 1

# Scribe digitizer: ~0.01 mm per unit (15624 x 20832 over a 157 x 210 mm panel),
# pressure 0..4095, tilt in 0.01 deg.
X_MAX, Y_MAX, P_MAX = 15624, 20832, 4095
AXES = {
    #            min     max    resolution
    ABS_X:        (0,     X_MAX, 100),       # units/mm
    ABS_Y:        (0,     Y_MAX, 100),
    ABS_PRESSURE: (0,     P_MAX, 0),
    ABS_DISTANCE: (0,     255,   0),
    ABS_TILT_X:   (-9000, 9000,  5730),      # units/radian (0.01 deg units)
    ABS_TILT_Y:   (-9000, 9000,  5730),
}
KEYS = (BTN_TOOL_PEN, BTN_TOOL_RUBBER, BTN_TOUCH, BTN_STYLUS, BTN_STYLUS2)

REMOTE_CMD = (
    'for d in /sys/class/input/event*; do '
    '[ "$(cat $d/device/name)" = WacomDigitizer ] && exec cat /dev/input/${d##*/}; '
    'done; echo "WacomDigitizer not found" >&2; exit 1'
)


def screen_aspect_auto():
    """Width/height of the first enabled KDE output, from kscreen-doctor."""
    try:
        out = subprocess.run(["kscreen-doctor", "-o"], capture_output=True, text=True, timeout=5).stdout
    except (OSError, subprocess.TimeoutExpired):
        return None
    m = re.search(r"Geometry:\s*\S*\s+(\d+)x(\d+)", re.sub(r"\x1b\[[0-9;]*m", "", out))
    return int(m.group(1)) / int(m.group(2)) if m else None


def kde_rotated_auto(name):
    """True if KDE's Drawing Tablet orientation rotates this device by 90/270 degrees.

    KDE stores a Qt::ScreenOrientation; Landscape (2) is the unrotated default for
    tablets, Portrait (1) / InvertedPortrait (4) mean rotated by 90 / 270 degrees.
    """
    try:
        text = open(os.path.expanduser("~/.config/kcminputrc")).read()
    except OSError:
        return False
    m = re.search(r"\[Libinput\]\[\d+\]\[\d+\]\[" + re.escape(name) + r"\][^\[]*?Orientation=(\d+)", text)
    return bool(m) and int(m.group(1)) in (1, 4)   # Qt::PortraitOrientation / InvertedPortrait


def parse_aspect(s):
    if s in ("auto", "none"):
        return screen_aspect_auto() if s == "auto" else None
    w, _, h = s.partition(":")
    return float(w) / float(h) if h else float(w)


def compute_mapping(aspect, rotated, fit):
    """Return (x_max, y_max, x_shift, y_shift) so the virtual tablet has the screen's shape.

    crop: use a centred band of the Kindle, whole screen reachable.
    pad:  use the whole Kindle, a band of the screen is unreachable.
    """
    if not aspect:
        return X_MAX, Y_MAX, 0, 0
    target = 1 / aspect if rotated else aspect       # wanted device-x / device-y ratio
    x_max, y_max, xs, ys = X_MAX, Y_MAX, 0, 0
    wider = X_MAX / Y_MAX > target
    if fit == "crop":
        if wider:
            x_max = round(Y_MAX * target); xs = -((X_MAX - x_max) // 2)
        else:
            y_max = round(X_MAX / target); ys = -((Y_MAX - y_max) // 2)
    else:
        if wider:
            y_max = round(X_MAX / target); ys = (y_max - Y_MAX) // 2
        else:
            x_max = round(Y_MAX * target); xs = (x_max - X_MAX) // 2
    return x_max, y_max, xs, ys


def create_device(name, x_max, y_max):
    axes = dict(AXES)
    axes[ABS_X] = (0, x_max, AXES[ABS_X][2])
    axes[ABS_Y] = (0, y_max, AXES[ABS_Y][2])
    fd = os.open("/dev/uinput", os.O_WRONLY | os.O_NONBLOCK)
    fcntl.ioctl(fd, UI_SET_EVBIT, EV_SYN)
    fcntl.ioctl(fd, UI_SET_EVBIT, EV_KEY)
    fcntl.ioctl(fd, UI_SET_EVBIT, EV_ABS)
    for k in KEYS:
        fcntl.ioctl(fd, UI_SET_KEYBIT, k)
    for code, (lo, hi, res) in axes.items():
        fcntl.ioctl(fd, UI_SET_ABSBIT, code)
        # struct uinput_abs_setup { __u16 code; (pad) struct input_absinfo {value,min,max,fuzz,flat,resolution} }
        fcntl.ioctl(fd, UI_ABS_SETUP, struct.pack("<H2xiiiiii", code, 0, lo, hi, 0, 0, res))
    # struct uinput_setup { struct input_id {bustype,vendor,product,version}; char name[80]; __u32 ff_effects_max }
    setup = struct.pack("<HHHH80sI", BUS_VIRTUAL, 0x1949, 0x5C21, 1, name.encode()[:79], 0)
    fcntl.ioctl(fd, UI_DEV_SETUP, setup)
    fcntl.ioctl(fd, UI_DEV_CREATE)
    return fd


def ssh_command(args):
    cmd = ["ssh", "-o", "LogLevel=ERROR", "-o", "ConnectTimeout=5",
           "-o", "ServerAliveInterval=5", f"{args.user}@{args.host}", REMOTE_CMD]
    if os.environ.get("SSHPASS") and shutil.which("sshpass"):
        cmd = ["sshpass", "-e"] + cmd
    return cmd


def read_exact(stream, n):
    buf = stream.read(n)
    while buf and len(buf) < n:                          # short read: finish the record
        more = stream.read(n - len(buf))
        if not more:
            return b""
        buf += more
    return buf


def events_ssh(args):
    """Yield (dev, type, code, value) from `cat /dev/input/eventN` over SSH (pen only)."""
    proc = subprocess.Popen(ssh_command(args), stdout=subprocess.PIPE, bufsize=0)
    try:
        while buf := read_exact(proc.stdout, KINDLE_EVENT.size):
            _, _, etype, code, value = KINDLE_EVENT.unpack(buf)
            yield DEV_PEN, etype, code, value
    finally:
        proc.terminate()


def events_tcp(args):
    """Yield (dev, type, code, value) from the scribe-padd daemon."""
    try:
        sock = socket.create_connection((args.host, args.port), timeout=5)
    except OSError as e:
        print(f"cannot reach scribe-padd at {args.host}:{args.port}: {e} "
              f"(is it running? `make start`)", file=sys.stderr)
        return
    sock.settimeout(None)
    sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
    stream = sock.makefile("rb")
    try:
        hello = json.loads(stream.readline())
        for d in hello["devices"]:
            print(f"kindle {d['role']}: {d['name']} {d['path']}", file=sys.stderr)
            if d["role"] == "pen":
                got = (d["abs"]["0x00"][1], d["abs"]["0x01"][1], d["abs"]["0x18"][1])
                if got != (X_MAX, Y_MAX, P_MAX):
                    print(f"warning: pen ranges {got} differ from expected {(X_MAX, Y_MAX, P_MAX)}",
                          file=sys.stderr)
        sock.sendall(f"grab pen {int(args.grab_pen)}\ngrab touch {int(args.grab_touch)}\n".encode())
        while buf := read_exact(stream, TCP_RECORD.size):
            yield TCP_RECORD.unpack(buf)
    finally:
        sock.close()


def run(args, ufd):
    source = events_tcp(args) if args.transport == "tcp" else events_ssh(args)
    out = bytearray()
    frames, t0 = 0, time.monotonic()
    for dev, etype, code, value in source:
        if dev != DEV_PEN:
            continue                                     # touch: gestures come later
        if etype == EV_ABS:
            if code == ABS_X:
                if args.flip_x:
                    value = X_MAX - value
                value = min(max(value + args.x_shift, 0), args.x_max)
            elif code == ABS_Y:
                if args.flip_y:
                    value = Y_MAX - value
                value = min(max(value + args.y_shift, 0), args.y_max)
        elif etype not in (EV_KEY, EV_SYN):
            continue
        out += HOST_EVENT.pack(0, 0, etype, code, value)  # kernel stamps the time
        if etype == EV_SYN and code == SYN_REPORT:
            os.write(ufd, out)
            out.clear()
            frames += 1
            if args.verbose and frames % 360 == 0:
                dt = time.monotonic() - t0
                print(f"{frames} frames, {frames / dt:.0f} Hz", file=sys.stderr)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--host", default="192.168.15.244")
    ap.add_argument("--port", type=int, default=8234)
    ap.add_argument("--user", default="root", help="ssh user (--transport ssh)")
    ap.add_argument("--transport", choices=("tcp", "ssh"), default="tcp",
                    help="tcp: scribe-padd daemon (default); ssh: plain `cat` over SSH, no daemon")
    ap.add_argument("--grab-pen", action="store_true",
                    help="Kindle UI ignores the pen while connected (no ink on the Kindle)")
    ap.add_argument("--grab-touch", action="store_true",
                    help="Kindle UI ignores finger touches while connected")
    ap.add_argument("--name", default="Kindle Scribe Pen")
    ap.add_argument("--flip-x", action="store_true", help="mirror horizontally")
    ap.add_argument("--flip-y", action="store_true", help="mirror vertically")
    ap.add_argument("--aspect", default="auto",
                    help="screen aspect to match: 'auto' (kscreen-doctor), 'none', '16:10', '1.6'")
    ap.add_argument("--rotated", choices=("auto", "yes", "no"), default="auto",
                    help="Kindle held sideways (KDE orientation landscape); auto reads kcminputrc")
    ap.add_argument("--fit", choices=("crop", "pad"), default="crop",
                    help="crop: whole screen reachable, Kindle edges unused; pad: whole Kindle used")
    ap.add_argument("-v", "--verbose", action="store_true")
    args = ap.parse_args()

    aspect = parse_aspect(args.aspect)
    rotated = kde_rotated_auto(args.name) if args.rotated == "auto" else args.rotated == "yes"
    args.x_max, args.y_max, args.x_shift, args.y_shift = compute_mapping(aspect, rotated, args.fit)

    ufd = create_device(args.name, args.x_max, args.y_max)
    print(f"virtual tablet '{args.name}' created; streaming from {args.host} (Ctrl-C to stop)", file=sys.stderr)
    print(f"mapping: screen aspect {aspect and round(aspect, 3)}, rotated={rotated}, fit={args.fit}, "
          f"area {args.x_max}x{args.y_max} (shift {args.x_shift},{args.y_shift})", file=sys.stderr)
    try:
        while True:
            run(args, ufd)
            print("connection lost, reconnecting in 2 s…", file=sys.stderr)
            time.sleep(2)
    except KeyboardInterrupt:
        pass
    finally:
        fcntl.ioctl(ufd, UI_DEV_DESTROY)
        os.close(ufd)


if __name__ == "__main__":
    main()

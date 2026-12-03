#!/usr/bin/env python3
"""Use the Kindle Scribe as a Linux pen tablet.

Receives pen events from the scribe-padd daemon on the Kindle (TCP, default) or
from `cat /dev/input/eventN` over SSH, and replays them into a virtual tablet
created with /dev/uinput. libinput / KWin see a real pen tablet, so browsers
(Excalidraw) get pointerType "pen" with pressure + tilt.

Mapping is done here, not in KDE: leave KDE's Drawing Tablet orientation at its
default and map the tablet to the whole screen there.

    python3 tools/scribe_tablet.py -v                  # daemon must be running (make start)
    python3 tools/scribe_tablet.py --calibrate         # tap two corners of a screen zone, saved
    python3 tools/scribe_tablet.py --rotate 90         # Kindle held sideways (turned clockwise)
    python3 tools/scribe_tablet.py --region full       # ignore the saved zone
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

import gestures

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

# Scribe digitizer (reported by scribe-padd): 15624 x 20832 at ~100 units/mm,
# pressure 0..4095, distance 0..255, tilt -9000..9000 in 0.01 deg.
X_MAX, Y_MAX, P_MAX = 15624, 20832, 4095
RES = 100                                   # units/mm
TILT = 9000
KEYS = (BTN_TOOL_PEN, BTN_TOOL_RUBBER, BTN_TOUCH, BTN_STYLUS, BTN_STYLUS2)

CONFIG = os.path.expanduser("~/.config/scribe-pad/config.json")

REMOTE_CMD = (
    'for d in /sys/class/input/event*; do '
    '[ "$(cat $d/device/name)" = WacomDigitizer ] && exec cat /dev/input/${d##*/}; '
    'done; echo "WacomDigitizer not found" >&2; exit 1'
)


# ---------------------------------------------------------------- mapping

def screen_aspect_auto():
    """Width/height of the first enabled KDE output, from kscreen-doctor."""
    try:
        out = subprocess.run(["kscreen-doctor", "-o"], capture_output=True, text=True, timeout=5).stdout
    except (OSError, subprocess.TimeoutExpired):
        return None
    m = re.search(r"Geometry:\s*\S*\s+(\d+)x(\d+)", re.sub(r"\x1b\[[0-9;]*m", "", out))
    return int(m.group(1)) / int(m.group(2)) if m else None


def kde_orientation(name):
    """KDE Drawing Tablet orientation for this device (Qt::ScreenOrientation), or None."""
    try:
        text = open(os.path.expanduser("~/.config/kcminputrc")).read()
    except OSError:
        return None
    m = re.search(r"\[Libinput\]\[\d+\]\[\d+\]\[" + re.escape(name) + r"\][^\[]*?Orientation=(\d+)", text)
    return int(m.group(1)) if m else None


class Mapper:
    """Maps raw Kindle pen coordinates into a virtual tablet that KDE maps to the whole screen.

    Everything is worked out in "screen-aligned" Kindle units (u right, v down, after
    rotation). A rectangle of the Kindle (the active area) is mapped linearly onto the
    screen zone; the virtual device's range covers the whole screen at that scale.
    """

    def __init__(self, screen_aspect, region, rotate, fit, flip_x=False, flip_y=False):
        self.rotate, self.flip_x, self.flip_y = rotate, flip_x, flip_y
        ku, kv = (X_MAX, Y_MAX) if rotate in (0, 180) else (Y_MAX, X_MAX)
        fx, fy, fw, fh = region
        # screen in abstract units: width = aspect, height = 1
        tx, ty, tw, th = fx * screen_aspect, fy, fw * screen_aspect, fh
        r, k = tw / th, ku / kv
        if fit == "crop":       # part of the Kindle -> whole zone, no distortion
            if k > r:
                aw, ah = kv * r, kv
            else:
                aw, ah = ku, ku / r
            self.a0 = ((ku - aw) / 2, (kv - ah) / 2)
        elif fit == "pad":      # whole Kindle -> part of the zone, no distortion
            aw, ah = ku, kv
            self.a0 = (0.0, 0.0)
            if k > r:
                nh = tw / k
                ty, th = ty + (th - nh) / 2, nh
            else:
                nw = th * k
                tx, tw = tx + (tw - nw) / 2, nw
        else:                   # stretch: whole Kindle -> whole zone
            aw, ah = ku, kv
            self.a0 = (0.0, 0.0)
        self.aw, self.ah = aw, ah
        self.sx, self.sy = aw / tw, ah / th          # virtual units per abstract screen unit
        self.off = (tx * self.sx, ty * self.sy)
        self.vmax = (round(screen_aspect * self.sx), round(self.sy))
        self.active_mm = (aw / RES, ah / RES)

    def tilt(self, tx, ty):
        r = self.rotate
        if self.flip_x:
            tx = -tx
        if self.flip_y:
            ty = -ty
        return {0: (tx, ty), 90: (-ty, tx), 180: (-tx, -ty), 270: (ty, -tx)}[r]

    def screen_aligned(self, x, y):
        if self.flip_x:
            x = X_MAX - x
        if self.flip_y:
            y = Y_MAX - y
        r = self.rotate
        # rotate = how far the Kindle is turned clockwise from upright
        return {0: (x, y), 90: (Y_MAX - y, x), 180: (X_MAX - x, Y_MAX - y), 270: (y, X_MAX - x)}[r]

    def __call__(self, x, y):
        u, v = self.screen_aligned(x, y)
        u = min(max(u - self.a0[0], 0), self.aw)
        v = min(max(v - self.a0[1], 0), self.ah)
        return round(u + self.off[0]), round(v + self.off[1])

    def screen_fraction(self, x, y):
        vx, vy = self(x, y)
        return vx / self.vmax[0], vy / self.vmax[1]


def load_config():
    try:
        with open(CONFIG) as f:
            return json.load(f)
    except (OSError, ValueError):
        return {}


def save_config(cfg):
    os.makedirs(os.path.dirname(CONFIG), exist_ok=True)
    with open(CONFIG, "w") as f:
        json.dump(cfg, f, indent=2)


def parse_region(s, cfg):
    if s == "saved":
        return tuple(cfg.get("region", (0, 0, 1, 1)))
    if s == "full":
        return (0.0, 0.0, 1.0, 1.0)
    vals = tuple(float(v) for v in s.split(","))
    if len(vals) != 4:
        raise SystemExit("--region needs fx,fy,fw,fh (fractions of the screen)")
    return vals


# ---------------------------------------------------------------- uinput

def create_device(name, vmax):
    axes = {
        ABS_X: (0, vmax[0], RES),
        ABS_Y: (0, vmax[1], RES),
        ABS_PRESSURE: (0, P_MAX, 0),
        ABS_DISTANCE: (0, 255, 0),
        ABS_TILT_X: (-TILT, TILT, 5730),     # units/radian (0.01 deg units)
        ABS_TILT_Y: (-TILT, TILT, 5730),
    }
    fd = os.open("/dev/uinput", os.O_WRONLY | os.O_NONBLOCK)
    for ev in (EV_SYN, EV_KEY, EV_ABS):
        fcntl.ioctl(fd, UI_SET_EVBIT, ev)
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


# ---------------------------------------------------------------- transports

def read_exact(stream, n):
    buf = stream.read(n)
    while buf and len(buf) < n:                          # short read: finish the record
        more = stream.read(n - len(buf))
        if not more:
            return b""
        buf += more
    return buf


def ssh_command(args):
    cmd = ["ssh", "-o", "LogLevel=ERROR", "-o", "ConnectTimeout=5",
           "-o", "ServerAliveInterval=5", f"{args.user}@{args.host}", REMOTE_CMD]
    if os.environ.get("SSHPASS") and shutil.which("sshpass"):
        cmd = ["sshpass", "-e"] + cmd
    return cmd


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


# ---------------------------------------------------------------- main loop

class Calibration:
    """Pen hovers freely (cursor moves, nothing is clicked); each tap records a corner."""

    def __init__(self):
        self.corners = []
        print("calibration: hover the pen and TAP the TOP-LEFT corner of the zone, "
              "then the BOTTOM-RIGHT corner.", file=sys.stderr)

    def tap(self, frac):
        self.corners.append(frac)
        print(f"  corner {len(self.corners)}: {frac[0]:.3f}, {frac[1]:.3f}", file=sys.stderr)
        if len(self.corners) < 2:
            return None
        (x0, y0), (x1, y1) = self.corners
        x0, x1 = sorted((x0, x1))
        y0, y1 = sorted((y0, y1))
        return (round(x0, 4), round(y0, 4), round(x1 - x0, 4), round(y1 - y0, 4))


def run(args, ufd, mapper, calib=None, gest=None):
    source = events_tcp(args) if args.transport == "tcp" else events_ssh(args)
    raw = {ABS_X: 0, ABS_Y: 0, ABS_TILT_X: 0, ABS_TILT_Y: 0}
    pos_dirty = tilt_dirty = False
    out = bytearray()
    frames, t0 = 0, time.monotonic()
    for dev, etype, code, value in source:
        if dev == DEV_TOUCH:
            if gest:
                gest.touch_event(etype, code, value)
            continue
        if gest and etype == EV_KEY:
            gest.pen_event(etype, code, value)
        if etype == EV_ABS and code in raw:
            raw[code] = value
            if code in (ABS_X, ABS_Y):
                pos_dirty = True
            else:
                tilt_dirty = True
            continue
        if etype == EV_KEY and calib is not None and code == BTN_TOUCH:
            if value == 1:
                region = calib.tap(mapper.screen_fraction(raw[ABS_X], raw[ABS_Y]))
                if region:
                    return region
            continue                                     # never click while calibrating
        if etype == EV_ABS and calib is not None and code == ABS_PRESSURE:
            continue
        if etype not in (EV_KEY, EV_SYN, EV_ABS):
            continue
        if etype == EV_SYN and code == SYN_REPORT:
            # emit the rotated / mapped position and tilt once per frame
            if pos_dirty:
                vx, vy = mapper(raw[ABS_X], raw[ABS_Y])
                out += HOST_EVENT.pack(0, 0, EV_ABS, ABS_X, vx)
                out += HOST_EVENT.pack(0, 0, EV_ABS, ABS_Y, vy)
            if tilt_dirty:
                tx, ty = mapper.tilt(raw[ABS_TILT_X], raw[ABS_TILT_Y])
                out += HOST_EVENT.pack(0, 0, EV_ABS, ABS_TILT_X, tx)
                out += HOST_EVENT.pack(0, 0, EV_ABS, ABS_TILT_Y, ty)
            pos_dirty = tilt_dirty = False
            out += HOST_EVENT.pack(0, 0, etype, code, value)  # kernel stamps the time
            os.write(ufd, out)
            out.clear()
            frames += 1
            if args.verbose and frames % 360 == 0:
                dt = time.monotonic() - t0
                print(f"{frames} frames, {frames / dt:.0f} Hz", file=sys.stderr)
            continue
        out += HOST_EVENT.pack(0, 0, etype, code, value)
    return None


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--host", default="192.168.15.244")
    ap.add_argument("--port", type=int, default=8234)
    ap.add_argument("--user", default="root", help="ssh user (--transport ssh)")
    ap.add_argument("--transport", choices=("tcp", "ssh"), default="tcp",
                    help="tcp: scribe-padd daemon (default); ssh: plain `cat` over SSH, no daemon")
    ap.add_argument("--grab-pen", action="store_true",
                    help="Kindle UI ignores the pen while connected (no ink on the Kindle)")
    ap.add_argument("--no-gestures", action="store_true",
                    help="disable finger gestures (two-finger pan, pinch zoom, two-finger tap = undo)")
    ap.add_argument("--no-grab-touch", action="store_true",
                    help="let the Kindle UI also react to fingers while gestures are on")
    ap.add_argument("--pan-speed", type=float, default=1.0, help="pan speed multiplier")
    ap.add_argument("--zoom-speed", type=float, default=1.0, help="zoom speed multiplier")
    ap.add_argument("--name", default="Kindle Scribe Pen")
    ap.add_argument("--region", default="saved",
                    help="screen zone to map to: 'saved' (from --calibrate), 'full', or fx,fy,fw,fh fractions")
    ap.add_argument("--calibrate", action="store_true", help="pick the screen zone by tapping two corners")
    ap.add_argument("--rotate", type=int, choices=(0, 90, 180, 270), default=None,
                    help="how far the Kindle is turned clockwise from upright (default: saved or 0)")
    ap.add_argument("--fit", choices=("crop", "pad", "stretch"), default=None,
                    help="crop: whole zone reachable, Kindle edges unused (default); "
                         "pad: whole Kindle used, zone edges unreachable; stretch: both, distorted")
    ap.add_argument("--aspect", default="auto", help="screen width/height: 'auto' (kscreen-doctor), '16:10', '1.6'")
    ap.add_argument("--flip-x", action="store_true", help="mirror horizontally (raw axis)")
    ap.add_argument("--flip-y", action="store_true", help="mirror vertically (raw axis)")
    ap.add_argument("-v", "--verbose", action="store_true")
    args = ap.parse_args()

    cfg = load_config()
    rotate = args.rotate if args.rotate is not None else cfg.get("rotate", 0)
    fit = args.fit or cfg.get("fit", "crop")
    if args.aspect == "auto":
        aspect = screen_aspect_auto() or 16 / 10
    else:
        w, _, h = args.aspect.partition(":")
        aspect = float(w) / float(h) if h else float(w)
    if kde_orientation(args.name) not in (None, 0, 2):   # Qt Primary / Landscape = unrotated
        print("warning: KDE Drawing Tablet orientation is rotated for this device; set it back to the "
              "default and use --rotate here instead", file=sys.stderr)

    if args.calibrate:
        # full Kindle stretched over the full screen, so the cursor reaches every point
        mapper = Mapper(aspect, (0, 0, 1, 1), rotate, "stretch", args.flip_x, args.flip_y)
    else:
        mapper = Mapper(aspect, parse_region(args.region, cfg), rotate, fit, args.flip_x, args.flip_y)

    use_gestures = not args.no_gestures and not args.calibrate and args.transport == "tcp"
    args.grab_touch = use_gestures and not args.no_grab_touch
    ufd = create_device(args.name, mapper.vmax)
    gfd = gest = None
    if use_gestures:
        gfd = gestures.create_device("Kindle Scribe Gestures")
        gest = gestures.Gestures(gfd, mapper.tilt, gestures.PAN_SPEED * args.pan_speed,
                                 gestures.ZOOM_SPEED * args.zoom_speed, args.verbose)
    print(f"virtual tablet '{args.name}' created; streaming from {args.host} (Ctrl-C to stop)", file=sys.stderr)
    print(f"gestures: {'on (touch grabbed)' if args.grab_touch else 'on' if use_gestures else 'off'}",
          file=sys.stderr)
    if not args.calibrate:
        print(f"mapping: zone {parse_region(args.region, cfg)}, rotate={rotate}, fit={fit}, "
              f"active Kindle area {mapper.active_mm[0]:.0f}x{mapper.active_mm[1]:.0f} mm "
              f"(screen-aligned), screen aspect {aspect:.3f}", file=sys.stderr)
    try:
        while True:
            region = run(args, ufd, mapper, Calibration() if args.calibrate else None, gest)
            if region:
                cfg.update(region=list(region), rotate=rotate, fit=fit)
                save_config(cfg)
                probe = Mapper(aspect, region, rotate, fit)
                print(f"saved zone {region} to {CONFIG}; active Kindle area "
                      f"{probe.active_mm[0]:.0f}x{probe.active_mm[1]:.0f} mm with fit={fit}. "
                      f"Now run without --calibrate.", file=sys.stderr)
                return
            print("connection lost, reconnecting in 2 s…", file=sys.stderr)
            time.sleep(2)
    except KeyboardInterrupt:
        pass
    finally:
        if gest:
            gest.close()
            gestures.destroy_device(gfd)
        fcntl.ioctl(ufd, UI_DEV_DESTROY)
        os.close(ufd)


if __name__ == "__main__":
    main()

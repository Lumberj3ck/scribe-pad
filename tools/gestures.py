"""Two-finger gestures from the Kindle Scribe touchscreen -> wheel / Ctrl+wheel / Ctrl+Z.

The Scribe's "pt_mt" touchscreen is multitouch protocol B with 2 slots, positions
in display pixels (1860 x 2480, same orientation as the pen), ~80 Hz. It does not
flag palms (MT_TOOL_TYPE is always 0), so palms are rejected by contact size and by
ignoring touch while the pen is near the screen.

Output is a virtual mouse+keyboard (uinput), so it works in any app:
    one-finger drag  -> smooth scroll (pan)
    pinch            -> Ctrl + scroll (zoom only, never pans)
    two-finger tap   -> Ctrl+Z (undo)
"""
import fcntl
import math
import os
import struct
import time

EV_SYN, EV_KEY, EV_REL, EV_ABS = 0x00, 0x01, 0x02, 0x03
SYN_REPORT = 0
KEY_LEFTCTRL, KEY_Z = 29, 44
BTN_LEFT, BTN_RIGHT, BTN_MIDDLE = 0x110, 0x111, 0x112
BTN_TOOL_PEN, BTN_TOOL_RUBBER = 0x140, 0x141
REL_X, REL_Y, REL_HWHEEL, REL_WHEEL = 0x00, 0x01, 0x06, 0x08
REL_WHEEL_HI_RES, REL_HWHEEL_HI_RES = 0x0B, 0x0C
ABS_MT_SLOT, ABS_MT_TOUCH_MAJOR = 0x2F, 0x30
ABS_MT_POSITION_X, ABS_MT_POSITION_Y, ABS_MT_TRACKING_ID = 0x35, 0x36, 0x39
BUS_VIRTUAL = 0x06

UI_DEV_CREATE, UI_DEV_DESTROY = 0x5501, 0x5502
UI_DEV_SETUP = 0x405C5503
UI_SET_EVBIT, UI_SET_KEYBIT, UI_SET_RELBIT = 0x40045564, 0x40045565, 0x40045566

HOST_EVENT = struct.Struct("<qqHHi")
NOTCH = 120                      # hi-res units per wheel notch

# Tuning (Kindle display pixels / seconds)
# Contact sizes measured on a Scribe: fingertip 107-119, thumb ~240, palm 285-430
# (palm edges sometimes 60-130, but palms lift again within ~0.05 s).
PALM_MAJOR = 300                 # any contact bigger than this blocks all gestures
PAN_MAX_MAJOR = 180              # a pan only starts / continues with a fingertip-sized contact
TAP_MAX_MAJOR = 180              # two-finger tap: both contacts fingertip-sized
TAP_MIN_TIME = 0.05              # palms produce 0.01-0.02 s "taps"; real finger taps last longer
PEN_COOLDOWN = 0.4               # ignore touch this long after the pen leaves proximity
ROLLBACK_WINDOW = 1.0            # pen arriving this soon after a pan started undoes that pan
TAP_MAX_TIME = 0.25
TAP_MAX_MOVE = 30                # px
PAN_START = 15                   # px one finger must move before panning starts
ZOOM_START = 25                  # px the two fingers must spread/close before zooming starts
PAN_SPEED = 1.6                  # hi-res units per Kindle px (≈ content follows the fingers)
ZOOM_SPEED = 330                 # hi-res units per unit of log(distance ratio)


def create_device(name):
    fd = os.open("/dev/uinput", os.O_WRONLY | os.O_NONBLOCK)
    for ev in (EV_SYN, EV_KEY, EV_REL):
        fcntl.ioctl(fd, UI_SET_EVBIT, ev)
    for k in (KEY_LEFTCTRL, KEY_Z, BTN_LEFT, BTN_RIGHT, BTN_MIDDLE):
        fcntl.ioctl(fd, UI_SET_KEYBIT, k)
    for r in (REL_X, REL_Y, REL_WHEEL, REL_HWHEEL, REL_WHEEL_HI_RES, REL_HWHEEL_HI_RES):
        fcntl.ioctl(fd, UI_SET_RELBIT, r)
    setup = struct.pack("<HHHH80sI", BUS_VIRTUAL, 0x1949, 0x5C22, 1, name.encode()[:79], 0)
    fcntl.ioctl(fd, UI_DEV_SETUP, setup)
    fcntl.ioctl(fd, UI_DEV_CREATE)
    return fd


def destroy_device(fd):
    fcntl.ioctl(fd, UI_DEV_DESTROY)
    os.close(fd)


class Wheel:
    """Accumulates fractional hi-res scroll and emits hi-res + legacy notch events."""

    def __init__(self, hires_code, legacy_code):
        self.hires_code, self.legacy_code = hires_code, legacy_code
        self.frac = 0.0       # sub-unit remainder of hi-res
        self.notch = 0        # hi-res units not yet reported as a legacy notch

    def events(self, amount):
        self.frac += amount
        units = int(self.frac)
        self.frac -= units
        if not units:
            return []
        out = [(EV_REL, self.hires_code, units)]
        self.notch += units
        notches = int(self.notch / NOTCH)
        if notches:
            self.notch -= notches * NOTCH
            out.append((EV_REL, self.legacy_code, notches))
        return out


class Gestures:
    def __init__(self, fd, rotate_delta, pan_speed=PAN_SPEED, zoom_speed=ZOOM_SPEED, verbose=False):
        self.fd = fd
        self.rotate_delta = rotate_delta      # (dx, dy) Kindle -> screen-aligned
        self.pan_speed, self.zoom_speed, self.verbose = pan_speed, zoom_speed, verbose
        self.slots = {}                       # slot -> {"x","y","major"}
        self.slot = 0
        self.pen_near = False
        self.pen_left = 0.0
        self.wheel_v = Wheel(REL_WHEEL_HI_RES, REL_WHEEL)
        self.wheel_h = Wheel(REL_HWHEEL_HI_RES, REL_HWHEEL)
        self.g = None                         # active two-finger gesture
        self.wait_all_up = False              # after a gesture, ignore until all fingers lift
        self.ctrl = False
        self.session = None                   # stats from first contact until all fingers are up

    # ---- output
    def emit(self, events):
        if not events:
            return
        buf = b"".join(HOST_EVENT.pack(0, 0, t, c, v) for t, c, v in events)
        os.write(self.fd, buf + HOST_EVENT.pack(0, 0, EV_SYN, SYN_REPORT, 0))

    def set_ctrl(self, down):
        if down != self.ctrl:
            self.ctrl = down
            self.emit([(EV_KEY, KEY_LEFTCTRL, int(down))])

    def undo(self):
        self.emit([(EV_KEY, KEY_LEFTCTRL, 1), (EV_KEY, KEY_Z, 1)])
        self.emit([(EV_KEY, KEY_Z, 0), (EV_KEY, KEY_LEFTCTRL, 0)])
        self.log("two-finger tap -> undo")
        if self.session:
            self.session["did"] = "undo"

    def log(self, msg):
        if self.verbose:
            print(f"gesture: {msg}", flush=True)

    # ---- input
    def pen_event(self, etype, code, value):
        if etype == EV_KEY and code in (BTN_TOOL_PEN, BTN_TOOL_RUBBER):
            self.pen_near = bool(value)
            if not value:
                self.pen_left = time.monotonic()
            elif self.g:
                self.end(cancel=True, rollback=True)    # palm-pan just before the pen arrived

    def touch_event(self, etype, code, value):
        if etype == EV_ABS:
            if code == ABS_MT_SLOT:
                self.slot = value
            elif code == ABS_MT_TRACKING_ID:
                if value < 0:
                    self.slots.pop(self.slot, None)
                else:
                    self.slots[self.slot] = {}
            elif code in (ABS_MT_POSITION_X, ABS_MT_POSITION_Y, ABS_MT_TOUCH_MAJOR):
                key = {ABS_MT_POSITION_X: "x", ABS_MT_POSITION_Y: "y", ABS_MT_TOUCH_MAJOR: "major"}[code]
                self.slots.setdefault(self.slot, {})[key] = value
        elif etype == EV_SYN and code == SYN_REPORT:
            self.frame()

    # ---- recognition
    def frame(self):
        now = time.monotonic()
        contacts = [c for c in self.slots.values() if "x" in c and "y" in c]
        n = len(contacts)
        if n == 0:
            if self.g:
                self.end()
            self.wait_all_up = False
            if self.session:
                ss, self.session = self.session, None
                self.log(f"touch: fingers={ss['n']} size_max={ss['major']} "
                         f"pen_nearby={'yes' if ss['pen'] else 'no'} did={ss['did'] or 'nothing'} "
                         f"({now - ss['t0']:.2f}s)")
            return
        ss = self.session = self.session or {"t0": now, "n": 0, "major": 0, "pen": False, "did": ""}
        ss["n"] = max(ss["n"], n)
        ss["major"] = max([ss["major"]] + [c.get("major", 0) for c in contacts])
        ss["pen"] = ss["pen"] or self.pen_near or now - self.pen_left < PEN_COOLDOWN
        blocked = (self.pen_near or now - self.pen_left < PEN_COOLDOWN
                   or any(c.get("major", 0) > PALM_MAJOR for c in contacts))
        if blocked:
            if self.g:
                self.end(cancel=True, rollback=True)
            self.wait_all_up = True
            return
        if self.wait_all_up:
            return
        if self.g and self.g["n"] != n:
            if self.g["n"] == 1 and n == 2 and not self.g["active"]:
                self.end(cancel=True)        # 2nd finger landed before any pan: pinch / tap
                self.wait_all_up = False
            else:
                self.end()                   # finger lifted (or 3rd landed): stop until all up
                return

        if n == 1:
            (a,) = contacts
            cx, cy, dist = a["x"], a["y"], 0.0
        else:
            a, b = contacts[:2]
            cx, cy = (a["x"] + b["x"]) / 2, (a["y"] + b["y"]) / 2
            dist = max(math.hypot(a["x"] - b["x"], a["y"] - b["y"]), 1.0)

        if not self.g:
            self.g = {"n": n, "t0": now, "c0": (cx, cy), "d0": dist,
                      "last_c": (cx, cy), "last_d": dist, "active": False, "moved": 0.0,
                      "major": 0, "sum_v": 0, "sum_h": 0}
            return
        g = self.g
        drift = math.hypot(cx - g["c0"][0], cy - g["c0"][1])
        spread = abs(dist - g["d0"])
        g["moved"] = max(g["moved"], drift, spread)
        g["major"] = max([g["major"]] + [c.get("major", 0) for c in contacts])

        if n == 1:                                    # one finger: pan
            if g["major"] > PAN_MAX_MAJOR:            # too big for a fingertip: thumb or palm edge
                if g["active"]:
                    self.end(cancel=True, rollback=True)
                return                                # never pans, but a 2nd finger may still pinch
            if not g["active"]:
                if drift < PAN_START:
                    return
                g["active"] = True
                g["t_active"] = now
                self.session["did"] = "pan"
                self.log("pan")
            else:
                dx, dy = self.rotate_delta(cx - g["last_c"][0], cy - g["last_c"][1])
                self.set_ctrl(False)
                # content follows the finger: drag down = scroll up (+wheel), right = scroll left (-hwheel)
                evs = self.wheel_v.events(dy * self.pan_speed) + self.wheel_h.events(-dx * self.pan_speed)
                for _, code, v in evs:
                    if code == REL_WHEEL_HI_RES:
                        g["sum_v"] += v
                    elif code == REL_HWHEEL_HI_RES:
                        g["sum_h"] += v
                self.emit(evs)
        else:                                         # two fingers: zoom only
            if not g["active"]:
                if spread < ZOOM_START:
                    return
                g["active"] = True
                self.set_ctrl(True)
                self.session["did"] = "zoom"
                self.log("zoom")
            else:
                self.emit(self.wheel_v.events(math.log(dist / g["last_d"]) * self.zoom_speed))
        g["last_c"], g["last_d"] = (cx, cy), dist

    def end(self, cancel=False, rollback=False):
        g, self.g = self.g, None
        self.set_ctrl(False)
        self.wait_all_up = True
        if g and g["n"] == 1 and g["active"]:
            recent = time.monotonic() - g["t_active"] < ROLLBACK_WINDOW
            if rollback and recent and (g["sum_v"] or g["sum_h"]):
                # scroll back exactly what this pan scrolled: it was a palm, not a finger
                self.emit(self.wheel_v.events(-g["sum_v"]) + self.wheel_h.events(-g["sum_h"]))
                self.log(f"pan rolled back (palm before pen), contact size max={g['major']}")
                if self.session:
                    self.session["did"] = "pan, rolled back"
            else:
                self.log(f"pan end, contact size max={g['major']}")
        if cancel or not g:
            return
        held = time.monotonic() - g["t0"]
        if (g["n"] == 2 and not g["active"] and TAP_MIN_TIME <= held < TAP_MAX_TIME
                and g["moved"] < TAP_MAX_MOVE and g["major"] <= TAP_MAX_MAJOR):
            self.undo()

    def close(self):
        self.set_ctrl(False)

#!/usr/bin/env python3
"""Phase 0: decode raw Linux input_event bytes streamed from the Kindle.

Usage:
    ssh root@192.168.15.244 cat /dev/input/event3 | python3 tools/pen_dump.py
    ssh root@192.168.15.244 cat /dev/input/event3 | python3 tools/pen_dump.py --summary

The Kindle userspace is 32-bit, so input_event is 16 bytes:
    u32 tv_sec, u32 tv_usec, u16 type, u16 code, s32 value
"""
import argparse
import struct
import sys

EV = {0x00: "SYN", 0x01: "KEY", 0x03: "ABS", 0x04: "MSC"}
ABS = {
    0x00: "X", 0x01: "Y", 0x18: "PRESSURE", 0x19: "DISTANCE",
    0x1A: "TILT_X", 0x1B: "TILT_Y", 0x2F: "MT_SLOT", 0x30: "MT_TOUCH_MAJOR",
    0x35: "MT_POSITION_X", 0x36: "MT_POSITION_Y", 0x37: "MT_TOOL_TYPE",
    0x39: "MT_TRACKING_ID",
}
KEY = {
    0x140: "BTN_TOOL_PEN", 0x141: "BTN_TOOL_RUBBER", 0x14A: "BTN_TOUCH",
    0x14B: "BTN_STYLUS", 0x14C: "BTN_STYLUS2", 0x145: "BTN_TOOL_FINGER",
}


def name(etype, code):
    if etype == 0x03:
        return ABS.get(code, f"abs_{code:#x}")
    if etype == 0x01:
        return KEY.get(code, f"key_{code:#x}")
    return f"{code:#x}"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--size", type=int, default=16, choices=(16, 24),
                    help="input_event size (16 on 32-bit userspace, 24 on 64-bit)")
    ap.add_argument("--summary", action="store_true",
                    help="only print min/max per axis and seen keys on Ctrl-C/EOF")
    args = ap.parse_args()

    fmt = "<IIHHi" if args.size == 16 else "<QQHHi"
    stream = sys.stdin.buffer
    ranges, keys, frames, t_first, t_last = {}, set(), 0, None, None

    try:
        while True:
            buf = stream.read(args.size)
            if len(buf) < args.size:
                break
            sec, usec, etype, code, value = struct.unpack(fmt, buf)
            t = sec + usec / 1e6
            t_first = t if t_first is None else t_first
            t_last = t
            if etype == 0x03:
                lo, hi = ranges.get(code, (value, value))
                ranges[code] = (min(lo, value), max(hi, value))
            elif etype == 0x01:
                keys.add(code)
            elif etype == 0x00 and code == 0:
                frames += 1
            if not args.summary:
                tag = EV.get(etype, f"type_{etype:#x}")
                if etype == 0x00:
                    print(f"{t:.6f} ---- SYN")
                else:
                    print(f"{t:.6f} {tag:<4} {name(etype, code):<16} {value}")
                sys.stdout.flush()
    except KeyboardInterrupt:
        pass

    print("\n=== summary ===", file=sys.stderr)
    for code, (lo, hi) in sorted(ranges.items()):
        print(f"ABS {name(0x03, code):<16} min={lo:<7} max={hi}", file=sys.stderr)
    print("KEYS:", ", ".join(name(0x01, k) for k in sorted(keys)) or "-", file=sys.stderr)
    if t_first is not None and t_last > t_first:
        print(f"frames={frames}  ~{frames / (t_last - t_first):.0f} Hz", file=sys.stderr)


if __name__ == "__main__":
    main()

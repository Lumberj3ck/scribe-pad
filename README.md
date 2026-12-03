# scribe-pad

Use a jailbroken Kindle Scribe as a pen tablet for the PC (Excalidraw, Krita, …).

```
Kindle Scribe                                   PC (Linux, KDE Wayland tested)
scribe-padd (Go, static armv7)   ── TCP ──▶     scribe-pad (Go, static amd64)
  reads WacomDigitizer + pt_mt                    virtual pen tablet via /dev/uinput
  optional EVIOCGRAB                              + gesture device (wheel, Ctrl, Z)
```

## Status

- Phase 0 — pen probed: `/dev/input/event2` "WacomDigitizer", 15624×20832 (~0.01 mm),
  pressure 0..4095, tilt in 0.01°, ~360 Hz. Touch: "pt_mt" (multitouch type B).
- Phase 1 — `tools/scribe_tablet.py` streams the pen over SSH into a uinput tablet. Works.
- Phase 2 — `scribe-padd` daemon on the Kindle: TCP transport, optional grab, keep-awake.
- Gestures (`tools/gestures.py`): one-finger drag = pan, two-finger pinch = zoom (Ctrl+wheel),
  two-finger tap = undo (Ctrl+Z). Palm rejection by pen proximity, contact size
  (fingertip ~110, thumb ~240, palm 285–430) and rollback of palm pans. Touch is grabbed
  on the Kindle while connected.

## Device facts (Kindle Scribe 1st gen, fw 5.20.2.0.1)

| path | name | what |
|---|---|---|
| `/dev/input/event2` | WacomDigitizer | raw pen (not grabbed by Amazon's WetInkHandler) |
| `/dev/input/event3` | pt_mt | touchscreen, MT protocol B, **2 slots**, 1860×2480 px, ~80 Hz, no palm flag |
| `/dev/input/event5` | stylus-custom | WetInkHandler's re-emitted pen (sparse) |

## Usage

```sh
make deploy start                  # build daemon, copy to the Kindle, start it (needs SSHPASS or ssh key)
make host                          # build the PC bridge -> build/scribe-pad
make install                       # optional: copy it to ~/.local/bin/scribe-pad
build/scribe-pad -v                # run (Ctrl-C to stop)
build/scribe-pad -calibrate        # optional: map the Kindle to a screen zone
make test                          # unit tests (mapping, gestures)
```

On the Kindle, the "Scribe Pad" book starts/stops the daemon.
The original Python bridge (`tools/scribe_tablet.py`, also has an SSH `cat` transport) and
`tools/pen_dump.py` stay as prototypes/debug tools.

Map/rotate the tablet in KDE System Settings → Drawing Tablet; the host tool matches
the tablet's aspect ratio to the screen (`--fit crop|pad`).

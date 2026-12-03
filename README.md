# scribe-pad

Use a jailbroken Kindle Scribe as a pen tablet for the PC (Excalidraw, Krita, …).

**USB tablet mode** (recommended): the Kindle presents itself over USB as a HID pen tablet
plus a mouse/keyboard for gestures. No software on the PC.

```
Kindle Scribe                                         PC (Linux)
scribe-hid (Go, static armv7)                         hid-generic: "Kindle Scribe Pad"
  reads WacomDigitizer + pt_mt   ── USB HID ──▶         Stylus   (pen, pressure, tilt)
  gestures, crop to screen aspect                       Mouse    (hi-res wheel = pan/zoom)
configfs gadget: ECM net + FunctionFS HID              Keyboard (Ctrl, Z)
                 ── USB ECM ──▶ usb0 192.168.15.244 (SSH keeps working)
```

**Bridge mode** (the original): a daemon streams raw events over TCP to a PC program.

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

- USB tablet mode — `scribe-hid` + `kindle/hid-gadget.sh`: composite configfs gadget
  (ECM with Jobman's MACs/IP + FunctionFS HID). Pen not grabbed (Amazon ink stays);
  touch grabbed and keep-awake only while the pad is on. The pad is on only while the
  PC has the tablet active AND the pad notebook is open (appmgrd `activeContext`,
  polled every 0.5 s; NotebookId in `/var/local/scribe-pad/pad-notebook`, empty = any
  notebook). Everywhere else the Kindle works normally and sends nothing. Notes:
  - the UDC (mtu3) doesn't complete control OUT data stages for FunctionFS, so Linux's
    SET_REPORT for the wheel Resolution Multiplier fails; the descriptor pins the
    multiplier at 120 (physical min = max) so hi-res scrolling works anyway;
  - after a gadget swap the UDC may need a soft disconnect/connect to re-enumerate;
  - Jobman's dropbear binds to usb0 and dies with g_ether; the script restarts it.
  - tablet mode runs from `/var/local/scribe-pad` (ext3): `/mnt/us` is a FUSE filesystem
    that volumd locks around USB changes, and scribe-hid wedged there (threads stuck in
    D state) right after a switch.
  - the port is handed back to whatever had it: Amazon's file transfer (MTP, via volumd
    `useUsbForNetwork` 0) or Jobman's USB networking; ECM + SSH only in the latter case.

## Device facts (Kindle Scribe 1st gen, fw 5.20.2.0.1)

| path | name | what |
|---|---|---|
| `/dev/input/event2` | WacomDigitizer | raw pen (not grabbed by Amazon's WetInkHandler) |
| `/dev/input/event3` | pt_mt | touchscreen, MT protocol B, **2 slots**, 1860×2480 px, ~80 Hz, no palm flag |
| `/dev/input/event5` | stylus-custom | WetInkHandler's re-emitted pen (sparse) |

## Usage

USB tablet mode:

```sh
make deploy                        # build scribe-hid + daemon, copy them, the gadget script and the scriptlet
make tablet-on                     # switch the Kindle's USB port to tablet mode (or tap "Scribe Pad" on the Kindle)
make tablet-off                    # back to plain USB networking (a Kindle reboot also does this)
make tablet-log
```

The screen aspect is set on the Kindle (`scribe-hid -aspect 1.6`, default crop) since the
PC maps an absolute tablet onto the whole screen. Set `HID_ARGS` in `hid-gadget.sh`'s
environment to pass flags (`-aspect`, `-rotate`, `-pan-speed`, `-zoom-speed`, `-no-gestures`, `-v`).

Bridge mode:

```sh
make deploy start                  # build daemon, copy to the Kindle, start it (needs SSHPASS or ssh key)
make host                          # build the PC bridge -> build/scribe-pad
make install                       # optional: copy it to ~/.local/bin/scribe-pad
build/scribe-pad -v                # run (Ctrl-C to stop)
build/scribe-pad -calibrate        # optional: map the Kindle to a screen zone
make test                          # unit tests (mapping, gestures)
```

On the Kindle, the "Scribe Pad" book switches USB tablet mode on/off (`make start` runs the bridge daemon).
The original Python bridge (`tools/scribe_tablet.py`, also has an SSH `cat` transport) and
`tools/pen_dump.py` stay as prototypes/debug tools.

Map/rotate the tablet in KDE System Settings → Drawing Tablet; the host tool matches
the tablet's aspect ratio to the screen (`--fit crop|pad`).

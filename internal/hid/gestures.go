package hid

import (
	"bytes"
	"encoding/binary"

	u "scribe-pad/internal/uinput"
)

const (
	MouseReportID    = 2
	KeyboardReportID = 3

	// WheelMultiplier is the Resolution Multiplier the mouse offers. Linux enables
	// it at connect, so one wheel unit = 1/120 notch = one REL_WHEEL_HI_RES unit.
	WheelMultiplier = 120
)

// MultipliersOn is the mouse feature report with both Resolution Multipliers on.
//
// Linux always enables the multipliers with a SET_REPORT at connect, and if that
// request fails it falls back to whole notches (1 unit = 120 hi-res units). This
// gadget's controller doesn't complete control OUT data stages reliably, so the
// descriptor makes the outcome not matter: Linux computes the multiplier as
// value*(pmax-pmin)+pmin, and with physical min = max = 120 that is 120 whatever
// the value is.
var MultipliersOn = []byte{0x05}

// GestureDescriptor returns two more top-level collections for the same interface:
// a mouse (report 2: 3 buttons, X/Y, hi-res wheel and AC Pan) and a keyboard
// (report 3: modifiers + 6 keys). hid-generic makes each its own input device.
func GestureDescriptor() []byte {
	var b bytes.Buffer
	w := func(p ...byte) { b.Write(p) }
	reset := func() { w(0x55, 0x00, 0x65, 0x00, 0x35, 0x00, 0x45, 0x00) } // unit exp, unit, physical: globals leak between collections
	multiplier := func() {
		w(0x09, 0x48)                                   // Resolution Multiplier
		w(0x15, 0x00, 0x25, 0x01)                       // logical 0..1
		w(0x35, WheelMultiplier, 0x45, WheelMultiplier) // physical 120..120: see MultipliersOn
		w(0x75, 0x02, 0x95, 0x01, 0xB1, 0x02)           // 2-bit Feature
		w(0x35, 0x00, 0x45, 0x00)
	}
	rel16 := func(count byte) { w(0x16, 0x01, 0x80, 0x26, 0xFF, 0x7F, 0x75, 0x10, 0x95, count, 0x81, 0x06) }

	reset()
	w(0x05, 0x01, 0x09, 0x02, 0xA1, 0x01) // Generic Desktop / Mouse, Application
	w(0x85, MouseReportID)
	w(0x09, 0x01, 0xA1, 0x00) // Pointer, Physical
	w(0x05, 0x09, 0x19, 0x01, 0x29, 0x03, 0x15, 0x00, 0x25, 0x01, 0x75, 0x01, 0x95, 0x03, 0x81, 0x02)
	w(0x95, 0x05, 0x81, 0x03) // padding
	w(0x05, 0x01, 0x09, 0x30, 0x09, 0x31)
	rel16(2)
	w(0xA1, 0x02) // Logical: wheel + its multiplier
	multiplier()
	w(0x05, 0x01, 0x09, 0x38)
	rel16(1)
	w(0xC0)
	w(0xA1, 0x02) // Logical: horizontal pan + its multiplier
	multiplier()
	w(0x05, 0x0C, 0x0A, 0x38, 0x02) // Consumer / AC Pan
	rel16(1)
	w(0xC0)
	w(0x75, 0x04, 0x95, 0x01, 0xB1, 0x03) // feature padding
	w(0xC0, 0xC0)

	reset()
	w(0x05, 0x01, 0x09, 0x06, 0xA1, 0x01) // Generic Desktop / Keyboard, Application
	w(0x85, KeyboardReportID)
	w(0x05, 0x07, 0x19, 0xE0, 0x29, 0xE7, 0x15, 0x00, 0x25, 0x01, 0x75, 0x01, 0x95, 0x08, 0x81, 0x02)
	w(0x95, 0x06, 0x75, 0x08, 0x15, 0x00, 0x25, 0x65, 0x19, 0x00, 0x29, 0x65, 0x81, 0x00)
	w(0xC0)
	return b.Bytes()
}

// evdev key -> HID keyboard usage (only what gestures send).
var keyUsage = map[uint16]byte{u.KeyZ: 0x1D}

// evdev modifier key -> bit in the modifier byte.
var modBit = map[uint16]byte{u.KeyLeftCtrl: 0}

// GestureOutput turns the evdev-style events of package gestures into mouse and
// keyboard reports (it satisfies gestures.Output).
type GestureOutput struct {
	Push func([]byte)

	buttons, mods             byte
	keys                      []byte
	dx, dy, wheel, pan        int32
	mouseDirty, keyboardDirty bool
}

func (o *GestureOutput) Emit(typ, code uint16, value int32) {
	switch typ {
	case u.EvKey:
		on := value != 0
		if bit, ok := modBit[code]; ok {
			o.mods = setBit(o.mods, bit, on)
			o.keyboardDirty = true
		} else if us, ok := keyUsage[code]; ok {
			o.keys = removeByte(o.keys, us)
			if on && len(o.keys) < 6 {
				o.keys = append(o.keys, us)
			}
			o.keyboardDirty = true
		} else if code >= u.BtnLeft && code <= u.BtnMiddle {
			o.buttons = setBit(o.buttons, byte(code-u.BtnLeft), on)
			o.mouseDirty = true
		}
	case u.EvRel:
		switch code {
		case u.RelX:
			o.dx += value
		case u.RelY:
			o.dy += value
		case u.RelWheelHiRes:
			o.wheel += value
		case u.RelHWheelHiRes:
			o.pan += value
		default:
			return // legacy notches: the host derives them from hi-res
		}
		o.mouseDirty = true
	}
}

// Sync sends the keyboard report first, so Ctrl is down before a Ctrl+wheel.
func (o *GestureOutput) Sync() error {
	if o.keyboardDirty {
		r := make([]byte, 8)
		r[0], r[1] = KeyboardReportID, o.mods
		copy(r[2:], o.keys)
		o.Push(r)
		o.keyboardDirty = false
	}
	if o.mouseDirty {
		r := make([]byte, 10)
		r[0], r[1] = MouseReportID, o.buttons
		for i, v := range []int32{o.dx, o.dy, o.wheel, o.pan} {
			binary.LittleEndian.PutUint16(r[2+2*i:], uint16(int16(clamp16(v))))
		}
		o.Push(r)
		o.dx, o.dy, o.wheel, o.pan = 0, 0, 0, 0
		o.mouseDirty = false
	}
	return nil
}

func setBit(b, bit byte, on bool) byte {
	if on {
		return b | 1<<bit
	}
	return b &^ (1 << bit)
}

func removeByte(s []byte, v byte) []byte {
	out := s[:0]
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

func clamp16(v int32) int32 {
	if v > 32767 {
		return 32767
	}
	if v < -32767 {
		return -32767
	}
	return v
}

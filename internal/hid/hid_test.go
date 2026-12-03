package hid

import (
	"bytes"
	"testing"

	u "scribe-pad/internal/uinput"
)

func TestGestureOutputCtrlBeforeWheel(t *testing.T) {
	var got [][]byte
	o := &GestureOutput{Push: func(r []byte) { got = append(got, r) }}
	o.Emit(u.EvKey, u.KeyLeftCtrl, 1)
	o.Emit(u.EvRel, u.RelWheelHiRes, -30)
	o.Emit(u.EvRel, u.RelWheel, -1) // legacy: ignored
	o.Sync()
	if len(got) != 2 {
		t.Fatalf("want keyboard + mouse report, got %d", len(got))
	}
	if !bytes.Equal(got[0], []byte{KeyboardReportID, 1, 0, 0, 0, 0, 0, 0}) {
		t.Errorf("keyboard report % x", got[0])
	}
	if !bytes.Equal(got[1], []byte{MouseReportID, 0, 0, 0, 0, 0, 0xE2, 0xFF, 0, 0}) {
		t.Errorf("mouse report % x", got[1])
	}
	got = nil
	o.Emit(u.EvKey, u.KeyLeftCtrl, 1)
	o.Emit(u.EvKey, u.KeyZ, 1)
	o.Sync()
	o.Emit(u.EvKey, u.KeyZ, 0)
	o.Emit(u.EvKey, u.KeyLeftCtrl, 0)
	o.Sync()
	if len(got) != 2 || got[0][2] != 0x1D || got[1][1] != 0 || got[1][2] != 0 {
		t.Errorf("undo reports % x", got)
	}
}

func TestDescriptorsBalanced(t *testing.T) {
	d := append(ReportDescriptor(PenGeometry{XMax: 15624, YMax: 9765, WidthMM: 156, HeightMM: 98, PressureMax: 4095, TiltMax: 9000}), GestureDescriptor()...)
	depth := 0
	for i := 0; i < len(d); {
		item := d[i]
		size := int(item & 3)
		if size == 3 {
			size = 4
		}
		switch item & 0xFC {
		case 0xA0:
			depth++
		case 0xC0:
			depth--
		}
		i += 1 + size
		if i > len(d) {
			t.Fatal("truncated item")
		}
	}
	if depth != 0 {
		t.Fatalf("collections unbalanced: %d", depth)
	}
}

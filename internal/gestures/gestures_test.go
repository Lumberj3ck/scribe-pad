package gestures

import (
	"testing"
	"time"

	u "scribe-pad/internal/uinput"
)

type recorder struct {
	ctrl                  bool
	scroll, hscroll, zoom int32
	undos                 int
}

func (r *recorder) Emit(typ, code uint16, v int32) {
	switch {
	case typ == u.EvKey && code == u.KeyLeftCtrl:
		r.ctrl = v == 1
	case typ == u.EvKey && code == u.KeyZ && v == 1:
		r.undos++
	case typ == u.EvRel && code == u.RelWheelHiRes && r.ctrl:
		r.zoom += v
	case typ == u.EvRel && code == u.RelWheelHiRes:
		r.scroll += v
	case typ == u.EvRel && code == u.RelHWheelHiRes:
		r.hscroll += v
	}
}
func (r *recorder) Sync() error { return nil }

type pt struct{ x, y, major int32 }

func f(x, y int32) *pt                           { return &pt{x, y, 110} }
func fm(x, y, m int32) *pt                       { return &pt{x, y, m} }
func identity(dx, dy float64) (float64, float64) { return dx, dy }

type harness struct {
	t   time.Time
	rec *recorder
	g   *Gestures
}

func newHarness() *harness {
	h := &harness{t: time.Unix(1000, 0), rec: &recorder{}}
	h.g = New(h.rec, identity, PanSpeed, ZoomSpeed)
	h.g.Now = func() time.Time { return h.t }
	return h
}

// play feeds frames (2 slots each, nil = no finger), 12.5 ms apart, then lifts all.
func (h *harness) play(frames [][2]*pt) {
	var prev [2]*pt
	for _, fr := range append(frames, [2]*pt{}) {
		for s := 0; s < 2; s++ {
			h.g.TouchEvent(u.EvAbs, u.AbsMTSlot, int32(s))
			switch {
			case fr[s] == nil && prev[s] != nil:
				h.g.TouchEvent(u.EvAbs, u.AbsMTTracking, -1)
			case fr[s] != nil:
				if prev[s] == nil {
					h.g.TouchEvent(u.EvAbs, u.AbsMTTracking, int32(s))
				}
				h.g.TouchEvent(u.EvAbs, u.AbsMTPositionX, fr[s].x)
				h.g.TouchEvent(u.EvAbs, u.AbsMTPositionY, fr[s].y)
				h.g.TouchEvent(u.EvAbs, u.AbsMTMajor, fr[s].major)
			}
		}
		h.g.TouchEvent(u.EvSyn, u.SynReport, 0)
		prev = fr
		h.t = h.t.Add(12500 * time.Microsecond)
	}
}

func one(n int, fn func(i int32) *pt) [][2]*pt {
	var out [][2]*pt
	for i := 0; i < n; i++ {
		out = append(out, [2]*pt{fn(int32(i)), nil})
	}
	return out
}

func two(n int, fn func(i int32) (*pt, *pt)) [][2]*pt {
	var out [][2]*pt
	for i := 0; i < n; i++ {
		a, b := fn(int32(i))
		out = append(out, [2]*pt{a, b})
	}
	return out
}

func TestOneFingerPan(t *testing.T) {
	h := newHarness()
	h.play(one(30, func(i int32) *pt { return f(800, 1000+i*10) }))
	if h.rec.scroll <= 0 || h.rec.zoom != 0 || h.rec.undos != 0 || h.rec.ctrl {
		t.Fatalf("drag down should scroll up only: %+v", *h.rec)
	}
	h = newHarness()
	h.play(one(30, func(i int32) *pt { return f(800+i*10, 1000) }))
	if h.rec.hscroll >= 0 || h.rec.scroll != 0 {
		t.Fatalf("drag right should scroll left: %+v", *h.rec)
	}
}

func TestOneFingerTapDoesNothing(t *testing.T) {
	h := newHarness()
	h.play(one(3, func(int32) *pt { return f(800, 1000) }))
	if *h.rec != (recorder{}) {
		t.Fatalf("tap should do nothing: %+v", *h.rec)
	}
}

func TestPinchZoomsOnly(t *testing.T) {
	h := newHarness()
	h.play(two(40, func(i int32) (*pt, *pt) { return f(900-i*8, 1200), f(1000+i*8, 1200) }))
	if h.rec.zoom <= 0 || h.rec.scroll != 0 || h.rec.ctrl {
		t.Fatalf("spread should zoom in, Ctrl released: %+v", *h.rec)
	}
	h = newHarness() // one finger still, other moves closer
	h.play(two(40, func(i int32) (*pt, *pt) { return f(800, 1200), f(1400-i*15, 1600-i*10) }))
	if h.rec.zoom >= 0 || h.rec.scroll != 0 {
		t.Fatalf("one-sided pinch should zoom out: %+v", *h.rec)
	}
}

func TestTwoFingerDragDoesNothing(t *testing.T) {
	h := newHarness()
	h.play(two(40, func(i int32) (*pt, *pt) { return f(800, 1000+i*10), f(1000, 1000+i*10) }))
	if *h.rec != (recorder{}) {
		t.Fatalf("two-finger drag should do nothing: %+v", *h.rec)
	}
}

func TestTwoFingerTapUndo(t *testing.T) {
	h := newHarness()
	frames := [][2]*pt{{f(800, 1000), nil}}
	for i := 0; i < 8; i++ { // ~0.1 s
		frames = append(frames, [2]*pt{f(800, 1000), f(1000, 1000)})
	}
	frames = append(frames, [2]*pt{f(800, 1000), nil})
	h.play(frames)
	if h.rec.undos != 1 {
		t.Fatalf("two-finger tap should undo once: %+v", *h.rec)
	}
}

func TestPalmDoesNothing(t *testing.T) {
	cases := map[string][][2]*pt{
		"palm drag (345)":           one(30, func(i int32) *pt { return fm(800, 1000+i*10, 345) }),
		"palm 2-contact blip 0.02s": {{fm(800, 1000, 300), fm(900, 1100, 280)}, {fm(800, 1000, 300), fm(900, 1100, 280)}},
		"palm 2-contact (392)":      two(8, func(int32) (*pt, *pt) { return fm(800, 1000, 392), fm(900, 1100, 250) }),
		"small fast blip (130)":     {{fm(800, 1000, 130), fm(900, 1100, 130)}},
	}
	for name, frames := range cases {
		h := newHarness()
		h.play(frames)
		if *h.rec != (recorder{}) {
			t.Errorf("%s: should do nothing: %+v", name, *h.rec)
		}
	}
}

func TestThumbFirstPinch(t *testing.T) {
	h := newHarness()
	frames := one(3, func(int32) *pt { return fm(800, 1200, 238) })
	frames = append(frames, two(30, func(i int32) (*pt, *pt) { return fm(800, 1200, 238), f(1000+i*10, 1200) })...)
	h.play(frames)
	if h.rec.zoom <= 0 || h.rec.scroll != 0 {
		t.Fatalf("thumb-first pinch should zoom: %+v", *h.rec)
	}
}

func TestSecondFingerMidPanStops(t *testing.T) {
	h := newHarness()
	frames := one(20, func(i int32) *pt { return f(800, 1000+i*10) })
	frames = append(frames, two(20, func(i int32) (*pt, *pt) { return f(800, 1200), f(1000+i*10, 1200) })...)
	h.play(frames)
	if h.rec.scroll <= 0 || h.rec.zoom != 0 {
		t.Fatalf("pan then extra finger: pan only, no zoom: %+v", *h.rec)
	}
}

func TestPanGrowingIntoPalmRollsBack(t *testing.T) {
	h := newHarness()
	h.play(one(30, func(i int32) *pt {
		m := int32(110)
		if i >= 15 {
			m = 300
		}
		return fm(800, 1000+i*10, m)
	}))
	if h.rec.scroll < -1 || h.rec.scroll > 1 {
		t.Fatalf("pan should be rolled back to ~0, got %+v", *h.rec)
	}
}

func TestPenArrivalRollsBackRecentPan(t *testing.T) {
	for _, tc := range []struct {
		delay    time.Duration
		rollback bool
	}{{50 * time.Millisecond, true}, {2 * time.Second, false}} {
		h := newHarness()
		g := h.g
		g.TouchEvent(u.EvAbs, u.AbsMTSlot, 0)
		g.TouchEvent(u.EvAbs, u.AbsMTTracking, 0)
		for i := int32(0); i < 30; i++ {
			g.TouchEvent(u.EvAbs, u.AbsMTPositionX, 800)
			g.TouchEvent(u.EvAbs, u.AbsMTPositionY, 1000+i*8)
			g.TouchEvent(u.EvAbs, u.AbsMTMajor, 110)
			g.TouchEvent(u.EvSyn, u.SynReport, 0)
			h.t = h.t.Add(12500 * time.Microsecond)
		}
		h.t = h.t.Add(tc.delay)
		g.PenEvent(u.EvKey, u.BtnToolPen, 1)
		rolledBack := h.rec.scroll >= -1 && h.rec.scroll <= 1
		if rolledBack != tc.rollback {
			t.Errorf("pen after %v: rollback=%v want %v (%+v)", tc.delay, rolledBack, tc.rollback, *h.rec)
		}
	}
}

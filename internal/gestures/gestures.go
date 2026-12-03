// Package gestures turns Kindle Scribe touchscreen contacts into wheel / Ctrl+wheel / Ctrl+Z.
//
// The Scribe's "pt_mt" touchscreen is multitouch protocol B with 2 slots,
// positions in display pixels (1860 x 2480, same orientation as the pen), ~80 Hz.
// It does not flag palms, so palms are rejected by contact size, by ignoring touch
// while the pen is near, and by rolling back a pan when the pen arrives right after.
//
//	one-finger drag  -> smooth scroll (pan)
//	pinch            -> Ctrl + scroll (zoom only, never pans)
//	two-finger tap   -> Ctrl+Z (undo)
package gestures

import (
	"fmt"
	"math"
	"sort"
	"time"

	u "scribe-pad/internal/uinput"
)

// Tuning (Kindle display pixels / seconds).
// Contact sizes measured on a Scribe: fingertip 107-119, thumb ~240, palm 285-430
// (palm edges sometimes 60-130, but palms lift again within ~0.05 s).
const (
	PalmMajor      = 300 // any contact bigger than this blocks all gestures
	PanMaxMajor    = 180 // a pan only starts / continues with a fingertip-sized contact
	TapMaxMajor    = 180 // two-finger tap: both contacts fingertip-sized
	TapMinTime     = 50 * time.Millisecond
	TapMaxTime     = 250 * time.Millisecond
	TapMaxMove     = 30 // px
	PenCooldown    = 400 * time.Millisecond
	RollbackWindow = time.Second
	PanStart       = 15  // px one finger must move before panning starts
	ZoomStart      = 25  // px the two fingers must spread/close before zooming starts
	PanSpeed       = 1.6 // hi-res units per Kindle px (content follows the finger)
	ZoomSpeed      = 330 // hi-res units per unit of log(distance ratio)
	notch          = 120 // hi-res units per wheel notch
)

// Output is where gesture events go (a uinput device).
type Output interface {
	Emit(typ, code uint16, value int32)
	Sync() error
}

// DeviceConfig is the uinput config for the gesture device (mouse wheel + Ctrl/Z).
func DeviceConfig(name string) u.Config {
	return u.Config{
		Name: name, Vendor: 0x1949, Product: 0x5C22,
		Keys: []uint16{u.KeyLeftCtrl, u.KeyZ, u.BtnLeft, u.BtnRight, u.BtnMiddle},
		Rels: []uint16{u.RelX, u.RelY, u.RelWheel, u.RelHWheel, u.RelWheelHiRes, u.RelHWheelHiRes},
	}
}

type ev struct {
	typ, code uint16
	value     int32
}

// wheel accumulates fractional hi-res scroll and emits hi-res + legacy notch events.
type wheel struct {
	hires, legacy uint16
	frac          float64
	pending       int32
}

func (w *wheel) events(amount float64) []ev {
	w.frac += amount
	units := int32(w.frac) // truncates toward zero
	w.frac -= float64(units)
	if units == 0 {
		return nil
	}
	out := []ev{{u.EvRel, w.hires, units}}
	w.pending += units
	if n := w.pending / notch; n != 0 {
		w.pending -= n * notch
		out = append(out, ev{u.EvRel, w.legacy, n})
	}
	return out
}

type contact struct {
	x, y, major int32
	hasX, hasY  bool
}

type gesture struct {
	n                   int
	t0, tActive         time.Time
	c0x, c0y, d0        float64
	lastX, lastY, lastD float64
	active              bool
	moved               float64
	major               int32
	sumV, sumH          int32
}

type session struct {
	t0    time.Time
	n     int
	major int32
	pen   bool
	did   string
}

type Gestures struct {
	out       Output
	delta     func(dx, dy float64) (float64, float64) // Kindle -> screen-aligned
	panSpeed  float64
	zoomSpeed float64
	Log       func(string) // nil = quiet
	Now       func() time.Time
	slots     map[int32]*contact
	slot      int32
	penNear   bool
	penLeft   time.Time
	wheelV    wheel
	wheelH    wheel
	g         *gesture
	waitAllUp bool
	ctrl      bool
	sess      *session
}

func New(out Output, delta func(dx, dy float64) (float64, float64), panSpeed, zoomSpeed float64) *Gestures {
	return &Gestures{
		out: out, delta: delta, panSpeed: panSpeed, zoomSpeed: zoomSpeed,
		Now:    time.Now,
		slots:  map[int32]*contact{},
		wheelV: wheel{hires: u.RelWheelHiRes, legacy: u.RelWheel},
		wheelH: wheel{hires: u.RelHWheelHiRes, legacy: u.RelHWheel},
	}
}

// ---- output

func (s *Gestures) emit(evs []ev) {
	if len(evs) == 0 {
		return
	}
	for _, e := range evs {
		s.out.Emit(e.typ, e.code, e.value)
	}
	s.out.Sync()
}

func (s *Gestures) setCtrl(down bool) {
	if down == s.ctrl {
		return
	}
	s.ctrl = down
	v := int32(0)
	if down {
		v = 1
	}
	s.emit([]ev{{u.EvKey, u.KeyLeftCtrl, v}})
}

func (s *Gestures) undo() {
	s.emit([]ev{{u.EvKey, u.KeyLeftCtrl, 1}, {u.EvKey, u.KeyZ, 1}})
	s.emit([]ev{{u.EvKey, u.KeyZ, 0}, {u.EvKey, u.KeyLeftCtrl, 0}})
	s.log("two-finger tap -> undo")
	if s.sess != nil {
		s.sess.did = "undo"
	}
}

func (s *Gestures) log(format string, a ...any) {
	if s.Log != nil {
		s.Log(fmt.Sprintf(format, a...))
	}
}

// ---- input

// PenEvent feeds pen key events (proximity).
func (s *Gestures) PenEvent(typ, code uint16, value int32) {
	if typ != u.EvKey || (code != u.BtnToolPen && code != u.BtnToolRub) {
		return
	}
	s.penNear = value != 0
	if value == 0 {
		s.penLeft = s.Now()
	} else if s.g != nil {
		s.end(true, true) // palm-pan just before the pen arrived
	}
}

// TouchEvent feeds raw touchscreen events.
func (s *Gestures) TouchEvent(typ, code uint16, value int32) {
	switch {
	case typ == u.EvAbs && code == u.AbsMTSlot:
		s.slot = value
	case typ == u.EvAbs && code == u.AbsMTTracking:
		if value < 0 {
			delete(s.slots, s.slot)
		} else {
			s.slots[s.slot] = &contact{}
		}
	case typ == u.EvAbs && (code == u.AbsMTPositionX || code == u.AbsMTPositionY || code == u.AbsMTMajor):
		c := s.slots[s.slot]
		if c == nil {
			c = &contact{}
			s.slots[s.slot] = c
		}
		switch code {
		case u.AbsMTPositionX:
			c.x, c.hasX = value, true
		case u.AbsMTPositionY:
			c.y, c.hasY = value, true
		default:
			c.major = value
		}
	case typ == u.EvSyn && code == u.SynReport:
		s.frame()
	}
}

// Close releases Ctrl if a pinch was in progress.
func (s *Gestures) Close() { s.setCtrl(false) }

// ---- recognition

func (s *Gestures) contacts() []*contact {
	keys := make([]int32, 0, len(s.slots))
	for k, c := range s.slots {
		if c.hasX && c.hasY {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([]*contact, len(keys))
	for i, k := range keys {
		out[i] = s.slots[k]
	}
	return out
}

func maxMajor(m int32, cs []*contact) int32 {
	for _, c := range cs {
		if c.major > m {
			m = c.major
		}
	}
	return m
}

func (s *Gestures) frame() {
	now := s.Now()
	cs := s.contacts()
	n := len(cs)
	if n == 0 {
		if s.g != nil {
			s.end(false, false)
		}
		s.waitAllUp = false
		if ss := s.sess; ss != nil {
			s.sess = nil
			pen, did := "no", ss.did
			if ss.pen {
				pen = "yes"
			}
			if did == "" {
				did = "nothing"
			}
			s.log("touch: fingers=%d size_max=%d pen_nearby=%s did=%s (%.2fs)",
				ss.n, ss.major, pen, did, now.Sub(ss.t0).Seconds())
		}
		return
	}
	penRecent := s.penNear || now.Sub(s.penLeft) < PenCooldown
	if s.sess == nil {
		s.sess = &session{t0: now}
	}
	if n > s.sess.n {
		s.sess.n = n
	}
	s.sess.major = maxMajor(s.sess.major, cs)
	s.sess.pen = s.sess.pen || penRecent

	if penRecent || maxMajor(0, cs) > PalmMajor {
		if s.g != nil {
			s.end(true, true)
		}
		s.waitAllUp = true
		return
	}
	if s.waitAllUp {
		return
	}
	if s.g != nil && s.g.n != n {
		if s.g.n == 1 && n == 2 && !s.g.active {
			s.end(true, false) // 2nd finger landed before any pan: pinch / tap
			s.waitAllUp = false
		} else {
			s.end(false, false) // finger lifted (or 3rd landed): stop until all up
			return
		}
	}

	var cx, cy, dist float64
	if n == 1 {
		cx, cy = float64(cs[0].x), float64(cs[0].y)
	} else {
		a, b := cs[0], cs[1]
		cx, cy = float64(a.x+b.x)/2, float64(a.y+b.y)/2
		dist = math.Max(math.Hypot(float64(a.x-b.x), float64(a.y-b.y)), 1)
	}
	if s.g == nil {
		s.g = &gesture{n: n, t0: now, c0x: cx, c0y: cy, d0: dist, lastX: cx, lastY: cy, lastD: dist}
		return
	}
	g := s.g
	drift := math.Hypot(cx-g.c0x, cy-g.c0y)
	spread := math.Abs(dist - g.d0)
	g.moved = math.Max(g.moved, math.Max(drift, spread))
	g.major = maxMajor(g.major, cs)

	if n == 1 { // one finger: pan
		if g.major > PanMaxMajor { // too big for a fingertip: thumb or palm edge
			if g.active {
				s.end(true, true)
			}
			return // never pans, but a 2nd finger may still pinch
		}
		if !g.active {
			if drift < PanStart {
				return
			}
			g.active, g.tActive = true, now
			s.sess.did = "pan"
			s.log("pan")
		} else {
			dx, dy := s.delta(cx-g.lastX, cy-g.lastY)
			s.setCtrl(false)
			// content follows the finger: drag down = scroll up (+wheel), right = scroll left (-hwheel)
			evs := append(s.wheelV.events(dy*s.panSpeed), s.wheelH.events(-dx*s.panSpeed)...)
			for _, e := range evs {
				switch e.code {
				case u.RelWheelHiRes:
					g.sumV += e.value
				case u.RelHWheelHiRes:
					g.sumH += e.value
				}
			}
			s.emit(evs)
		}
	} else { // two fingers: zoom only
		if !g.active {
			if spread < ZoomStart {
				return
			}
			g.active = true
			s.setCtrl(true)
			s.sess.did = "zoom"
			s.log("zoom")
		} else {
			s.emit(s.wheelV.events(math.Log(dist/g.lastD) * s.zoomSpeed))
		}
	}
	g.lastX, g.lastY, g.lastD = cx, cy, dist
}

func (s *Gestures) end(cancel, rollback bool) {
	g := s.g
	s.g = nil
	s.setCtrl(false)
	s.waitAllUp = true
	now := s.Now()
	if g != nil && g.n == 1 && g.active {
		recent := now.Sub(g.tActive) < RollbackWindow
		if rollback && recent && (g.sumV != 0 || g.sumH != 0) {
			// scroll back exactly what this pan scrolled: it was a palm, not a finger
			s.emit(append(s.wheelV.events(float64(-g.sumV)), s.wheelH.events(float64(-g.sumH))...))
			s.log("pan rolled back (palm before pen), contact size max=%d", g.major)
			if s.sess != nil {
				s.sess.did = "pan, rolled back"
			}
		} else {
			s.log("pan end, contact size max=%d", g.major)
		}
	}
	if cancel || g == nil {
		return
	}
	held := now.Sub(g.t0)
	if g.n == 2 && !g.active && held >= TapMinTime && held < TapMaxTime &&
		g.moved < TapMaxMove && g.major <= TapMaxMajor {
		s.undo()
	}
}

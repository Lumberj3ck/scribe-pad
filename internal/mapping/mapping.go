// Package mapping maps raw Kindle Scribe pen coordinates onto a virtual tablet
// whose range KDE maps to the whole screen.
//
// Everything is worked out in "screen-aligned" Kindle units (u right, v down,
// after rotation). A rectangle of the Kindle (the active area) is mapped linearly
// onto a screen zone; the virtual device's range covers the whole screen at that
// scale, so crop/pad keep shapes undistorted.
package mapping

import (
	"fmt"
	"math"
)

// Scribe digitizer (as reported by scribe-padd): ~100 units/mm.
const (
	XMax = 15624
	YMax = 20832
	Res  = 100 // units/mm
)

// Fit modes.
const (
	Crop    = "crop"    // part of the Kindle -> whole zone, no distortion
	Pad     = "pad"     // whole Kindle -> part of the zone, no distortion
	Stretch = "stretch" // whole Kindle -> whole zone, distorted
)

// Region is a screen zone as fractions of the screen: x, y, width, height.
type Region [4]float64

// Full is the whole screen.
var Full = Region{0, 0, 1, 1}

type Mapper struct {
	rotate       int
	flipX, flipY bool
	a0x, a0y     float64 // active area origin (screen-aligned Kindle units)
	aw, ah       float64 // active area size
	offX, offY   float64 // virtual offset of the zone
	VMaxX, VMaxY int32   // virtual device range
	ActiveMM     [2]float64
}

// New builds a mapper. screenAspect is width/height; rotate is how far the
// Kindle is turned clockwise from upright (0, 90, 180, 270).
func New(screenAspect float64, region Region, rotate int, fit string, flipX, flipY bool) (*Mapper, error) {
	if rotate%90 != 0 || rotate < 0 || rotate > 270 {
		return nil, fmt.Errorf("rotate must be 0, 90, 180 or 270")
	}
	m := &Mapper{rotate: rotate, flipX: flipX, flipY: flipY}
	ku, kv := float64(XMax), float64(YMax)
	if rotate == 90 || rotate == 270 {
		ku, kv = kv, ku
	}
	// screen in abstract units: width = aspect, height = 1
	tx, ty := region[0]*screenAspect, region[1]
	tw, th := region[2]*screenAspect, region[3]
	if tw <= 0 || th <= 0 {
		return nil, fmt.Errorf("empty region %v", region)
	}
	r, k := tw/th, ku/kv
	switch fit {
	case Crop:
		if k > r {
			m.aw, m.ah = kv*r, kv
		} else {
			m.aw, m.ah = ku, ku/r
		}
		m.a0x, m.a0y = (ku-m.aw)/2, (kv-m.ah)/2
	case Pad:
		m.aw, m.ah = ku, kv
		if k > r {
			nh := tw / k
			ty, th = ty+(th-nh)/2, nh
		} else {
			nw := th * k
			tx, tw = tx+(tw-nw)/2, nw
		}
	case Stretch:
		m.aw, m.ah = ku, kv
	default:
		return nil, fmt.Errorf("unknown fit %q (crop, pad, stretch)", fit)
	}
	sx, sy := m.aw/tw, m.ah/th // virtual units per abstract screen unit
	m.offX, m.offY = tx*sx, ty*sy
	m.VMaxX, m.VMaxY = int32(math.Round(screenAspect*sx)), int32(math.Round(sy))
	m.ActiveMM = [2]float64{m.aw / Res, m.ah / Res}
	return m, nil
}

// Delta rotates/flips a direction vector (tilt, touch movement) into screen alignment.
func (m *Mapper) Delta(dx, dy float64) (float64, float64) {
	if m.flipX {
		dx = -dx
	}
	if m.flipY {
		dy = -dy
	}
	switch m.rotate {
	case 90:
		return -dy, dx
	case 180:
		return -dx, -dy
	case 270:
		return dy, -dx
	}
	return dx, dy
}

// Tilt maps pen tilt (0.01 degree units).
func (m *Mapper) Tilt(tx, ty int32) (int32, int32) {
	x, y := m.Delta(float64(tx), float64(ty))
	return int32(x), int32(y)
}

func (m *Mapper) screenAligned(x, y float64) (float64, float64) {
	if m.flipX {
		x = XMax - x
	}
	if m.flipY {
		y = YMax - y
	}
	switch m.rotate {
	case 90:
		return YMax - y, x
	case 180:
		return XMax - x, YMax - y
	case 270:
		return y, XMax - x
	}
	return x, y
}

func clamp(v, lo, hi float64) float64 { return math.Min(math.Max(v, lo), hi) }

// Map converts a raw pen position to virtual device coordinates.
func (m *Mapper) Map(x, y int32) (int32, int32) {
	u, v := m.screenAligned(float64(x), float64(y))
	u = clamp(u-m.a0x, 0, m.aw)
	v = clamp(v-m.a0y, 0, m.ah)
	return int32(math.Round(u + m.offX)), int32(math.Round(v + m.offY))
}

// ScreenFraction returns where a raw pen position lands on the screen (0..1).
func (m *Mapper) ScreenFraction(x, y int32) (float64, float64) {
	vx, vy := m.Map(x, y)
	return float64(vx) / float64(m.VMaxX), float64(vy) / float64(m.VMaxY)
}

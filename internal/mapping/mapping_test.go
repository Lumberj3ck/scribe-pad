package mapping

import (
	"math"
	"testing"
)

const aspect = 1325.0 / 828

func near(a, b float64) bool { return math.Abs(a-b) < 0.002 }

func TestUprightFullCrop(t *testing.T) {
	m, err := New(aspect, Full, 0, Crop, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if m.VMaxX != XMax || math.Abs(float64(m.VMaxY)-9764) > 1 {
		t.Fatalf("vmax %d x %d", m.VMaxX, m.VMaxY)
	}
	if !near(float64(m.VMaxX)/float64(m.VMaxY), aspect) {
		t.Fatalf("virtual tablet should have the screen's shape")
	}
}

func TestZoneCornersAndRotation(t *testing.T) {
	zone := Region{0, 0.1375, 0.995, 0.858}
	m, _ := New(aspect, zone, 90, Crop, false, false)
	// Kindle turned clockwise: its raw top-left lands at the zone's top-right.
	fx, fy := m.ScreenFraction(0, 0)
	if !near(fx, 0.995) || !near(fy, 0.1375) {
		t.Fatalf("raw (0,0) -> %.3f,%.3f", fx, fy)
	}
	fx, fy = m.ScreenFraction(0, YMax)
	if !near(fx, 0) || !near(fy, 0.1375) {
		t.Fatalf("raw (0,YMax) -> %.3f,%.3f", fx, fy)
	}
}

func TestCirclesStayRound(t *testing.T) {
	for _, rot := range []int{0, 90, 180, 270} {
		for _, fit := range []string{Crop, Pad} {
			m, _ := New(aspect, Region{0, 0.1375, 0.995, 0.858}, rot, fit, false, false)
			cx, cy := int32(XMax/2), int32(YMax/2)
			x0, y0 := m.ScreenFraction(cx, cy)
			x1, y1 := m.ScreenFraction(cx+500, cy)
			x2, y2 := m.ScreenFraction(cx, cy+500)
			d1 := math.Hypot((x1-x0)*1325, (y1-y0)*828)
			d2 := math.Hypot((x2-x0)*1325, (y2-y0)*828)
			if math.Abs(d1-d2) > 0.5 {
				t.Errorf("rot %d %s: 5 mm along x = %.1f px, along y = %.1f px", rot, fit, d1, d2)
			}
		}
	}
}

func TestDeltaMatchesPositions(t *testing.T) {
	for _, rot := range []int{0, 90, 180, 270} {
		m, _ := New(aspect, Full, rot, Stretch, false, false)
		x0, y0 := m.Map(5000, 8000)
		x1, y1 := m.Map(5100, 8000) // +100 raw x
		dx, dy := m.Delta(100, 0)
		if math.Signbit(float64(x1-x0)) != math.Signbit(dx) && x1 != x0 ||
			math.Signbit(float64(y1-y0)) != math.Signbit(dy) && y1 != y0 {
			t.Errorf("rot %d: position moved (%d,%d) but delta says (%.0f,%.0f)", rot, x1-x0, y1-y0, dx, dy)
		}
	}
}

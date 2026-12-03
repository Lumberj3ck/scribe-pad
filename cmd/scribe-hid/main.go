// scribe-hid: serve the Kindle Scribe pen as a USB HID pen tablet through
// FunctionFS, so the PC needs no bridge. Started by kindle/hid-gadget.sh before
// the gadget is bound. The pen is read without grabbing it, so Amazon's notebook
// keeps drawing ink as before.
//
// The screen shape is applied here (crop by default), because the host maps an
// absolute tablet onto the whole screen: -aspect must match the PC's screen.
package main

import (
	"encoding/binary"
	"flag"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"scribe-pad/internal/hid"
	"scribe-pad/internal/mapping"
	"scribe-pad/internal/uinput"
)

func main() {
	dir := flag.String("ffs", "/dev/usb-ffs/hid", "mounted FunctionFS instance")
	penName := flag.String("pen", "WacomDigitizer", "input device name of the pen")
	aspect := flag.Float64("aspect", 1.6, "PC screen width/height")
	rotate := flag.Int("rotate", 0, "how far the Kindle is turned clockwise (0, 90, 180, 270)")
	fit := flag.String("fit", mapping.Crop, "crop, pad or stretch")
	fake := flag.Bool("fake", false, "hover the cursor in circles instead of reading the pen")
	fakeFor := flag.Duration("fake-for", 8*time.Second, "how long -fake hovers before leaving range")
	ready := flag.String("ready", "", "file to create once descriptors are written")
	verbose := flag.Bool("v", false, "log pen down/up")
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	m, err := mapping.New(*aspect, mapping.Full, *rotate, *fit, false, false)
	if err != nil {
		log.Fatal(err)
	}
	geo := hid.PenGeometry{
		XMax: m.VMaxX, YMax: m.VMaxY,
		WidthMM: m.ActiveMM[0], HeightMM: m.ActiveMM[1],
		PressureMax: 4095, TiltMax: 9000,
	}
	if *fake {
		geo = hid.PenGeometry{XMax: mapping.XMax, YMax: mapping.YMax,
			WidthMM: mapping.XMax / mapping.Res, HeightMM: mapping.YMax / mapping.Res,
			PressureMax: 4095, TiltMax: 9000}
	}

	var pen *os.File
	if !*fake {
		path, err := findDevice(*penName)
		if err != nil {
			log.Fatalf("pen %q: %v", *penName, err)
		}
		if pen, err = os.Open(path); err != nil {
			log.Fatal(err)
		}
		log.Printf("pen %s, tablet %dx%d (%.0fx%.0f mm)", path, geo.XMax, geo.YMax, geo.WidthMM, geo.HeightMM)
	}

	fn, err := hid.Open(*dir, "Kindle Scribe Pen", hid.ReportDescriptor(geo))
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("hid function ready on %s", *dir)
	if *ready != "" {
		os.WriteFile(*ready, nil, 0o644)
	}

	// Reports go through a queue so a host that isn't polling never stalls the pen reader.
	q := make(chan []byte, 256)
	go func() {
		for r := range q {
			if err := fn.Send(r); err != nil {
				log.Printf("send: %v", err)
			}
		}
	}()
	push := func(r []byte) {
		select {
		case q <- r:
		default: // host not reading; drop
		}
	}

	if *fake {
		fakeHover(fn, push, *fakeFor)
	}
	readPen(pen, m, push, *verbose)
}

func readPen(pen *os.File, m *mapping.Mapper, push func([]byte), verbose bool) {
	var s hid.PenState
	var rawX, rawY, tiltX, tiltY int32
	buf := make([]byte, 16*64) // struct input_event is 16 bytes on the Kindle (32-bit)
	for {
		n, err := pen.Read(buf)
		if err != nil {
			log.Fatalf("pen: %v", err)
		}
		for off := 0; off+16 <= n; off += 16 {
			typ := binary.LittleEndian.Uint16(buf[off+8:])
			code := binary.LittleEndian.Uint16(buf[off+10:])
			val := int32(binary.LittleEndian.Uint32(buf[off+12:]))
			switch typ {
			case uinput.EvKey:
				on := val != 0
				switch code {
				case uinput.BtnToolPen:
					s.InRange = on
				case uinput.BtnToolRub:
					s.InRange, s.Eraser = on, on
				case uinput.BtnTouch:
					s.Tip = on
					if verbose {
						log.Printf("tip %v", on)
					}
				case uinput.BtnStylus:
					s.Barrel = on
				}
			case uinput.EvAbs:
				switch code {
				case uinput.AbsX:
					rawX = val
				case uinput.AbsY:
					rawY = val
				case uinput.AbsPressure:
					s.Pressure = val
				case uinput.AbsTiltX:
					tiltX = val
				case uinput.AbsTiltY:
					tiltY = val
				}
			case uinput.EvSyn:
				if code != uinput.SynReport {
					continue
				}
				out := s
				out.X, out.Y = m.Map(rawX, rawY)
				out.TiltX, out.TiltY = m.Tilt(tiltX, tiltY)
				if !out.Tip {
					out.Pressure = 0
				}
				if !out.InRange {
					out = hid.PenState{X: out.X, Y: out.Y}
					s.Eraser = false
				}
				push(hid.PenReport(out))
			}
		}
	}
}

func fakeHover(fn *hid.Function, push func([]byte), d time.Duration) {
	for !fn.Enabled() {
		time.Sleep(50 * time.Millisecond)
	}
	log.Printf("fake: hovering for %v", d)
	t0 := time.Now()
	for t := time.Duration(0); t < d; t = time.Since(t0) {
		a := math.Mod(t.Seconds(), 2) / 2 * 2 * math.Pi
		push(hid.PenReport(hid.PenState{
			InRange: true,
			X:       int32(mapping.XMax/2 + 2000*math.Cos(a)),
			Y:       int32(mapping.YMax/2 + 2000*math.Sin(a)),
		}))
		time.Sleep(10 * time.Millisecond)
	}
	push(hid.PenReport(hid.PenState{})) // out of range: release the cursor
	log.Printf("fake: done")
	select {}
}

func findDevice(name string) (string, error) {
	paths, _ := filepath.Glob("/sys/class/input/event*/device/name")
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err == nil && strings.TrimSpace(string(b)) == name {
			return "/dev/input/" + filepath.Base(filepath.Dir(filepath.Dir(p))), nil
		}
	}
	return "", os.ErrNotExist
}

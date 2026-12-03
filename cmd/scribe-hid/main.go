// scribe-hid: serve the Kindle Scribe as a USB HID pen tablet (plus a mouse and
// keyboard for finger gestures) through FunctionFS, so the PC needs no bridge.
// Started by kindle/hid-gadget.sh before the gadget is bound. The pen is read
// without grabbing it, so Amazon's notebook keeps drawing ink as before; the
// touchscreen is grabbed, and the Kindle kept awake, only while a PC is using us.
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
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"scribe-pad/internal/gestures"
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
	touchName := flag.String("touch", "pt_mt", "input device name of the touchscreen")
	noGestures := flag.Bool("no-gestures", false, "pen only: no finger gestures, touch never grabbed")
	panSpeed := flag.Float64("pan-speed", 1, "pan speed factor")
	zoomSpeed := flag.Float64("zoom-speed", 1, "zoom speed factor")
	notebookFile := flag.String("notebook-file", "/var/local/scribe-pad/pad-notebook",
		"file holding the NotebookId the pad works in (missing/empty: any notebook)")
	grabPen := flag.Bool("grab-pen", true, "in the pad notebook the Kindle ignores the pen (no ink there); false keeps the ink")
	verbose := flag.Bool("v", false, "log pen down/up and gestures")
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

	var touch *os.File
	if !*fake && !*noGestures {
		path, err := findDevice(*touchName)
		if err != nil {
			log.Fatalf("touch %q: %v", *touchName, err)
		}
		if touch, err = os.Open(path); err != nil {
			log.Fatal(err)
		}
		log.Printf("touch %s", path)
	}

	desc := hid.ReportDescriptor(geo)
	if touch != nil {
		desc = append(desc, hid.GestureDescriptor()...)
	}
	fn, err := hid.Open(*dir, "Kindle Scribe Pen", desc)
	if err != nil {
		log.Fatal(err)
	}
	fn.SetFeature(hid.MouseReportID, hid.MultipliersOn)

	// Reports go through a queue so a host that isn't polling never stalls the pen reader.
	q := make(chan []byte, 256)
	go func() {
		for r := range q {
			if err := fn.Send(r); err != nil {
				log.Printf("send: %v", err)
			}
		}
	}()
	send := func(r []byte) {
		select {
		case q <- r:
		default: // host not reading; drop
		}
	}

	p := &pad{touch: touch, pen: pen, grabPen: *grabPen, send: send, notebook: readNotebook(*notebookFile)}
	if p.notebook == "" {
		log.Printf("pad works in any notebook (%s missing or empty)", *notebookFile)
	} else {
		log.Printf("pad works in notebook %s", p.notebook)
	}
	if touch != nil {
		p.g = gestures.New(&hid.GestureOutput{Push: p.push}, m.Delta,
			gestures.PanSpeed**panSpeed, gestures.ZoomSpeed**zoomSpeed)
		if *verbose {
			p.g.Log = func(s string) { log.Print(s) }
		}
	}
	fn.OnActive = p.setHost
	go p.watch(500 * time.Millisecond)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGUSR1)
	go func() {
		for sg := range sig {
			if sg == syscall.SIGUSR1 { // debugging: dump every goroutine to the log
				buf := make([]byte, 1<<20)
				log.Printf("goroutine dump:\n%s", buf[:runtime.Stack(buf, true)])
				continue
			}
			keepAwake(false) // closing the fds on exit releases the grab
			os.Exit(0)
		}
	}()

	log.Printf("hid function ready on %s", *dir)
	if *ready != "" {
		os.WriteFile(*ready, nil, 0o644)
	}

	if *fake {
		fakeHover(fn, send, *fakeFor)
	}
	if touch != nil {
		go readEvents(touch, "touch", func(typ, code uint16, val int32) {
			p.mu.Lock()
			p.g.TouchEvent(typ, code, val)
			p.mu.Unlock()
		})
	}
	penPush := func(r []byte) { // under the lock, so nothing slips out after the pad turns off
		p.mu.Lock()
		p.push(r)
		p.mu.Unlock()
	}
	readPen(pen, m, penPush, *verbose, func(typ, code uint16, val int32) {
		if p.g != nil {
			p.mu.Lock()
			p.g.PenEvent(typ, code, val)
			p.mu.Unlock()
		}
	})
}

// readEvents decodes 16-byte (32-bit userspace) input_events from f.
func readEvents(f *os.File, what string, handle func(typ, code uint16, val int32)) {
	buf := make([]byte, 16*64)
	for {
		n, err := f.Read(buf)
		if err != nil {
			log.Fatalf("%s: %v", what, err)
		}
		for off := 0; off+16 <= n; off += 16 {
			handle(binary.LittleEndian.Uint16(buf[off+8:]), binary.LittleEndian.Uint16(buf[off+10:]),
				int32(binary.LittleEndian.Uint32(buf[off+12:])))
		}
	}
}

const eviocgrab = 0x40044590 // _IOW('E', 0x90, int)

func grab(f *os.File, on bool) error {
	v := uintptr(0)
	if on {
		v = 1
	}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), eviocgrab, v); e != 0 {
		return e
	}
	return nil
}

func keepAwake(on bool) {
	v := "0"
	if on {
		v = "1"
	}
	if err := exec.Command("/usr/bin/lipc-set-prop", "com.lab126.powerd", "preventScreenSaver", v).Run(); err != nil {
		log.Printf("keep awake %v: %v", on, err)
	}
}

func readPen(pen *os.File, m *mapping.Mapper, push func([]byte), verbose bool, also func(typ, code uint16, val int32)) {
	var s hid.PenState
	var rawX, rawY, tiltX, tiltY int32
	readEvents(pen, "pen", func(typ, code uint16, val int32) {
		also(typ, code, val)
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
				return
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
	})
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

// scribe-pad runs on the Linux PC: it connects to scribe-padd on the Kindle Scribe
// and turns its pen into a virtual pen tablet and its touchscreen into gestures.
//
//	scribe-pad -v                    # daemon must be running on the Kindle
//	scribe-pad -calibrate            # tap two corners of a screen zone, saved
//	scribe-pad -rotate 90            # Kindle held sideways (turned clockwise)
//	scribe-pad -region full          # ignore the saved zone
//
// Mapping is done here, not in KDE: leave KDE's Drawing Tablet orientation at its
// default and map the tablet to the whole screen there.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"scribe-pad/internal/gestures"
	"scribe-pad/internal/mapping"
	u "scribe-pad/internal/uinput"
)

const (
	devPen   = 0
	devTouch = 1
	pMax     = 4095
	tilt     = 9000
)

type config struct {
	Region *mapping.Region `json:"region,omitempty"`
	Rotate *int            `json:"rotate,omitempty"`
	Fit    string          `json:"fit,omitempty"`
}

func configPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(dir, "scribe-pad", "config.json")
}

func loadConfig() config {
	var c config
	if b, err := os.ReadFile(configPath()); err == nil {
		json.Unmarshal(b, &c)
	}
	return c
}

func saveConfig(c config) error {
	p := configPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(p, b, 0o644)
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// screenAspect returns width/height of the first enabled KDE output (kscreen-doctor).
func screenAspect() (float64, bool) {
	out, err := exec.Command("kscreen-doctor", "-o").Output()
	if err != nil {
		return 0, false
	}
	m := regexp.MustCompile(`Geometry:\s*\S*\s+(\d+)x(\d+)`).FindStringSubmatch(ansi.ReplaceAllString(string(out), ""))
	if m == nil {
		return 0, false
	}
	w, _ := strconv.ParseFloat(m[1], 64)
	h, _ := strconv.ParseFloat(m[2], 64)
	return w / h, h > 0
}

// kdeOrientation is KDE's Drawing Tablet orientation for the device (Qt::ScreenOrientation), or -1.
func kdeOrientation(name string) int {
	home, _ := os.UserHomeDir()
	b, err := os.ReadFile(filepath.Join(home, ".config", "kcminputrc"))
	if err != nil {
		return -1
	}
	re := regexp.MustCompile(`\[Libinput\]\[\d+\]\[\d+\]\[` + regexp.QuoteMeta(name) + `\][^\[]*?Orientation=(\d+)`)
	m := re.FindSubmatch(b)
	if m == nil {
		return -1
	}
	v, _ := strconv.Atoi(string(m[1]))
	return v
}

func parseRegion(s string, cfg config) (mapping.Region, error) {
	switch s {
	case "saved":
		if cfg.Region != nil {
			return *cfg.Region, nil
		}
		return mapping.Full, nil
	case "full":
		return mapping.Full, nil
	}
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return mapping.Region{}, errors.New("-region needs fx,fy,fw,fh (fractions of the screen)")
	}
	var r mapping.Region
	for i, p := range parts {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return r, err
		}
		r[i] = v
	}
	return r, nil
}

func penDevice(name string, m *mapping.Mapper) (*u.Device, error) {
	return u.Create(u.Config{
		Name: name, Vendor: 0x1949, Product: 0x5C21,
		Keys: []uint16{u.BtnToolPen, u.BtnToolRub, u.BtnTouch, u.BtnStylus, u.BtnStylus2},
		Abs: []u.Axis{
			{Code: u.AbsX, Min: 0, Max: m.VMaxX, Res: mapping.Res},
			{Code: u.AbsY, Min: 0, Max: m.VMaxY, Res: mapping.Res},
			{Code: u.AbsPressure, Min: 0, Max: pMax},
			{Code: u.AbsDistance, Min: 0, Max: 255},
			{Code: u.AbsTiltX, Min: -tilt, Max: tilt, Res: 5730}, // units/radian (0.01 deg units)
			{Code: u.AbsTiltY, Min: -tilt, Max: tilt, Res: 5730},
		},
	})
}

// ---------------------------------------------------------------- daemon link

type hello struct {
	Proto   int `json:"proto"`
	Record  int `json:"record"`
	Devices []struct {
		Role string              `json:"role"`
		Name string              `json:"name"`
		Path string              `json:"path"`
		Abs  map[string][3]int32 `json:"abs"`
	} `json:"devices"`
}

type link struct {
	conn net.Conn
	r    *bufio.Reader
}

func dial(addr string, grabPen, grabTouch bool) (*link, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	conn.(*net.TCPConn).SetNoDelay(true)
	r := bufio.NewReader(conn)
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := r.ReadBytes('\n')
	conn.SetReadDeadline(time.Time{})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("reading hello: %w", err)
	}
	var h hello
	if err := json.Unmarshal(line, &h); err != nil || h.Record != 12 {
		conn.Close()
		return nil, fmt.Errorf("unexpected hello from daemon: %s", strings.TrimSpace(string(line)))
	}
	for _, d := range h.Devices {
		log.Printf("kindle %s: %s %s", d.Role, d.Name, d.Path)
		if d.Role == "pen" {
			got := [3]int32{d.Abs["0x00"][1], d.Abs["0x01"][1], d.Abs["0x18"][1]}
			if want := [3]int32{mapping.XMax, mapping.YMax, pMax}; got != want {
				log.Printf("warning: pen ranges %v differ from expected %v", got, want)
			}
		}
	}
	b2i := map[bool]int{false: 0, true: 1}
	fmt.Fprintf(conn, "grab pen %d\ngrab touch %d\n", b2i[grabPen], b2i[grabTouch])
	return &link{conn: conn, r: r}, nil
}

// next reads one record: dev, type, code, value.
func (l *link) next() (dev uint8, typ, code uint16, value int32, err error) {
	var b [12]byte
	if _, err = io.ReadFull(l.r, b[:]); err != nil {
		return
	}
	return b[0], binary.LittleEndian.Uint16(b[2:]), binary.LittleEndian.Uint16(b[4:]),
		int32(binary.LittleEndian.Uint32(b[8:])), nil
}

// ---------------------------------------------------------------- main loop

type calibration struct{ corners [][2]float64 }

func (c *calibration) tap(fx, fy float64) *mapping.Region {
	c.corners = append(c.corners, [2]float64{fx, fy})
	log.Printf("  corner %d: %.3f, %.3f", len(c.corners), fx, fy)
	if len(c.corners) < 2 {
		return nil
	}
	a, b := c.corners[0], c.corners[1]
	x0, x1 := min(a[0], b[0]), max(a[0], b[0])
	y0, y1 := min(a[1], b[1]), max(a[1], b[1])
	return &mapping.Region{x0, y0, x1 - x0, y1 - y0}
}

// stream forwards events until the link drops; returns a region when calibration completes.
func stream(l *link, pen *u.Device, m *mapping.Mapper, g *gestures.Gestures, cal *calibration, verbose bool) (*mapping.Region, error) {
	raw := map[uint16]int32{}
	var posDirty, tiltDirty bool
	frames, t0 := 0, time.Now()
	for {
		dev, typ, code, value, err := l.next()
		if err != nil {
			return nil, err
		}
		if dev == devTouch {
			if g != nil {
				g.TouchEvent(typ, code, value)
			}
			continue
		}
		if dev != devPen {
			continue
		}
		if g != nil && typ == u.EvKey {
			g.PenEvent(typ, code, value)
		}
		switch {
		case typ == u.EvAbs && (code == u.AbsX || code == u.AbsY):
			raw[code], posDirty = value, true
		case typ == u.EvAbs && (code == u.AbsTiltX || code == u.AbsTiltY):
			raw[code], tiltDirty = value, true
		case cal != nil && typ == u.EvKey && code == u.BtnTouch:
			if value == 1 {
				fx, fy := m.ScreenFraction(raw[u.AbsX], raw[u.AbsY])
				if r := cal.tap(fx, fy); r != nil {
					return r, nil
				}
			} // never click while calibrating
		case cal != nil && typ == u.EvAbs && code == u.AbsPressure:
		case typ == u.EvSyn && code == u.SynReport:
			if posDirty {
				vx, vy := m.Map(raw[u.AbsX], raw[u.AbsY])
				pen.Emit(u.EvAbs, u.AbsX, vx)
				pen.Emit(u.EvAbs, u.AbsY, vy)
			}
			if tiltDirty {
				tx, ty := m.Tilt(raw[u.AbsTiltX], raw[u.AbsTiltY])
				pen.Emit(u.EvAbs, u.AbsTiltX, tx)
				pen.Emit(u.EvAbs, u.AbsTiltY, ty)
			}
			posDirty, tiltDirty = false, false
			if err := pen.Sync(); err != nil {
				return nil, fmt.Errorf("uinput write: %w", err)
			}
			frames++
			if verbose && frames%360 == 0 {
				log.Printf("%d frames, %.0f Hz", frames, float64(frames)/time.Since(t0).Seconds())
			}
		case typ == u.EvKey || typ == u.EvAbs:
			pen.Emit(typ, code, value)
		}
	}
}

func main() {
	host := flag.String("host", "192.168.15.244", "Kindle address")
	port := flag.Int("port", 8234, "scribe-padd port")
	grabPen := flag.Bool("grab-pen", false, "Kindle UI ignores the pen while connected (no ink on the Kindle)")
	noGestures := flag.Bool("no-gestures", false, "disable finger gestures")
	noGrabTouch := flag.Bool("no-grab-touch", false, "let the Kindle UI also react to fingers while gestures are on")
	panSpeed := flag.Float64("pan-speed", 1, "pan speed multiplier")
	zoomSpeed := flag.Float64("zoom-speed", 1, "zoom speed multiplier")
	name := flag.String("name", "Kindle Scribe Pen", "virtual tablet name")
	regionFlag := flag.String("region", "saved", "screen zone: saved (from -calibrate), full, or fx,fy,fw,fh fractions")
	calibrate := flag.Bool("calibrate", false, "pick the screen zone by tapping two corners")
	rotateFlag := flag.Int("rotate", -1, "how far the Kindle is turned clockwise: 0, 90, 180, 270 (default: saved or 0)")
	fitFlag := flag.String("fit", "", "crop (default) | pad | stretch")
	aspectFlag := flag.String("aspect", "auto", "screen width/height: auto (kscreen-doctor), 16:10, 1.6")
	flipX := flag.Bool("flip-x", false, "mirror horizontally (raw axis)")
	flipY := flag.Bool("flip-y", false, "mirror vertically (raw axis)")
	verbose := flag.Bool("v", false, "verbose: frame rate and gesture log")
	flag.Parse()
	log.SetFlags(0)

	cfg := loadConfig()
	rotate := 0
	if cfg.Rotate != nil {
		rotate = *cfg.Rotate
	}
	if *rotateFlag >= 0 {
		rotate = *rotateFlag
	}
	fit := mapping.Crop
	if cfg.Fit != "" {
		fit = cfg.Fit
	}
	if *fitFlag != "" {
		fit = *fitFlag
	}
	aspect := 16.0 / 10
	if *aspectFlag == "auto" {
		if a, ok := screenAspect(); ok {
			aspect = a
		}
	} else if w, h, ok := strings.Cut(*aspectFlag, ":"); ok {
		fw, _ := strconv.ParseFloat(w, 64)
		fh, _ := strconv.ParseFloat(h, 64)
		aspect = fw / fh
	} else if a, err := strconv.ParseFloat(*aspectFlag, 64); err == nil {
		aspect = a
	}
	if o := kdeOrientation(*name); o != -1 && o != 0 && o != 2 { // Qt Primary / Landscape = unrotated
		log.Print("warning: KDE Drawing Tablet orientation is rotated for this device; set it back to the default and use -rotate here instead")
	}

	region, err := parseRegion(*regionFlag, cfg)
	if err != nil {
		log.Fatal(err)
	}
	var m *mapping.Mapper
	if *calibrate { // full Kindle stretched over the full screen, so the cursor reaches every point
		m, err = mapping.New(aspect, mapping.Full, rotate, mapping.Stretch, *flipX, *flipY)
	} else {
		m, err = mapping.New(aspect, region, rotate, fit, *flipX, *flipY)
	}
	if err != nil {
		log.Fatal(err)
	}

	pen, err := penDevice(*name, m)
	if err != nil {
		log.Fatal(err)
	}
	defer pen.Close()
	useGestures := !*noGestures && !*calibrate
	grabTouch := useGestures && !*noGrabTouch
	var gest *gestures.Gestures
	if useGestures {
		gdev, err := u.Create(gestures.DeviceConfig("Kindle Scribe Gestures"))
		if err != nil {
			log.Fatal(err)
		}
		defer gdev.Close()
		gest = gestures.New(gdev, m.Delta, gestures.PanSpeed**panSpeed, gestures.ZoomSpeed**zoomSpeed)
		if *verbose {
			gest.Log = func(s string) { log.Print("gesture: ", s) }
		}
		defer gest.Close()
	}
	addr := net.JoinHostPort(*host, strconv.Itoa(*port))
	log.Printf("virtual tablet %q created; streaming from %s (Ctrl-C to stop)", *name, addr)
	switch {
	case grabTouch:
		log.Print("gestures: on (touch grabbed)")
	case useGestures:
		log.Print("gestures: on")
	default:
		log.Print("gestures: off")
	}
	if *calibrate {
		log.Print("calibration: hover the pen and TAP the TOP-LEFT corner of the zone, then the BOTTOM-RIGHT corner.")
	} else {
		log.Printf("mapping: zone %v, rotate=%d, fit=%s, active Kindle area %.0fx%.0f mm (screen-aligned), screen aspect %.3f",
			region, rotate, fit, m.ActiveMM[0], m.ActiveMM[1], aspect)
	}

	// Ctrl-C / SIGTERM: close the link so stream() returns and the deferred cleanup runs.
	var stopping atomic.Bool
	var cur atomic.Pointer[link]
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		stopping.Store(true)
		if l := cur.Load(); l != nil {
			l.conn.Close()
		}
	}()

	var cal *calibration
	if *calibrate {
		cal = &calibration{}
	}
	for !stopping.Load() {
		l, err := dial(addr, *grabPen, grabTouch)
		if err != nil {
			log.Printf("cannot reach scribe-padd at %s: %v (is it running? tap the Scribe Pad book or `make start`)", addr, err)
		} else {
			cur.Store(l)
			if stopping.Load() { // signal raced the dial
				l.conn.Close()
			}
			r, err := stream(l, pen, m, gest, cal, *verbose)
			l.conn.Close()
			if r != nil {
				cfg.Region, cfg.Rotate, cfg.Fit = r, &rotate, fit
				if err := saveConfig(cfg); err != nil {
					log.Fatal(err)
				}
				probe, _ := mapping.New(aspect, *r, rotate, fit, false, false)
				log.Printf("saved zone %v to %s; active Kindle area %.0fx%.0f mm with fit=%s. Now run without -calibrate.",
					*r, configPath(), probe.ActiveMM[0], probe.ActiveMM[1], fit)
				return
			}
			if stopping.Load() {
				break
			}
			log.Printf("connection lost (%v)", err)
		}
		for i := 0; i < 20 && !stopping.Load(); i++ { // 2 s, but react to Ctrl-C quickly
			time.Sleep(100 * time.Millisecond)
		}
		if !stopping.Load() {
			log.Print("reconnecting…")
		}
	}
}

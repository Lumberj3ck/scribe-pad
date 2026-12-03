// scribe-padd runs on the Kindle Scribe and streams pen and touch input to the PC.
//
// Protocol (TCP, one client at a time; a new client replaces the old one):
//
//	daemon → host: one JSON "hello" line describing devices and their axes, then
//	               a stream of 12-byte little-endian event records:
//	                 u8 dev, u8 0, u16 type, u16 code, u16 0, i32 value
//	               records are flushed at every SYN_REPORT.
//	host → daemon: newline-terminated text commands:
//	                 grab <pen|touch> <0|1>
//	                 ping            (answered by nothing; keeps the link alive)
//
// Grabs (EVIOCGRAB) only apply while a client is connected, so the Kindle UI
// behaves normally whenever the PC side is not running.
package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

const (
	evSyn     = 0x00
	synReport = 0
	evAbs     = 0x03
	absCnt    = 0x40

	inputEventSize = 16 // 32-bit kernel: struct timeval {i32,i32} + u16 + u16 + i32
	recordSize     = 12

	devPen   = 0
	devTouch = 1
)

// ioctl numbers (asm-generic encoding, as used on ARM).
func ioc(dir, typ, nr, size uintptr) uintptr { return dir<<30 | size<<16 | typ<<8 | nr }

var (
	eviocgrab    = ioc(1, 'E', 0x90, 4)              // _IOW('E', 0x90, int)
	eviocgbitAbs = ioc(2, 'E', 0x20+evAbs, absCnt/8) // _IOC(READ, 'E', 0x20+EV_ABS, 8)
)

func eviocgabs(code int) uintptr { return ioc(2, 'E', 0x40+uintptr(code), 24) } // _IOR('E', 0x40+abs, input_absinfo)

func ioctl(fd uintptr, req uintptr, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg); e != 0 {
		return e
	}
	return nil
}

type absInfo struct {
	Value, Min, Max, Fuzz, Flat, Resolution int32
}

type device struct {
	ID   int                 `json:"id"`
	Role string              `json:"role"`
	Name string              `json:"name"`
	Path string              `json:"path"`
	Abs  map[string][3]int32 `json:"abs"` // code (hex) → [min, max, resolution]
	f    *os.File
}

func findDevice(name string) (string, error) {
	matches, _ := filepath.Glob("/sys/class/input/event*/device/name")
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err == nil && strings.TrimSpace(string(b)) == name {
			return "/dev/input/" + filepath.Base(filepath.Dir(filepath.Dir(m))), nil
		}
	}
	return "", fmt.Errorf("input device %q not found", name)
}

func openDevice(id int, role, name string) (*device, error) {
	path, err := findDevice(name)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	d := &device{ID: id, Role: role, Name: name, Path: path, Abs: map[string][3]int32{}, f: f}
	var bits [absCnt / 8]byte
	if err := ioctl(f.Fd(), eviocgbitAbs, uintptr(unsafe.Pointer(&bits[0]))); err != nil {
		return nil, fmt.Errorf("%s: EVIOCGBIT: %w", path, err)
	}
	for code := 0; code < absCnt; code++ {
		if bits[code/8]&(1<<(code%8)) == 0 {
			continue
		}
		var ai absInfo
		if err := ioctl(f.Fd(), eviocgabs(code), uintptr(unsafe.Pointer(&ai))); err == nil {
			d.Abs[fmt.Sprintf("0x%02x", code)] = [3]int32{ai.Min, ai.Max, ai.Resolution}
		}
	}
	return d, nil
}

func (d *device) setGrab(on bool) error {
	v := uintptr(0)
	if on {
		v = 1
	}
	return ioctl(d.f.Fd(), eviocgrab, v)
}

// server holds the single active client and the grab state.
type server struct {
	mu      sync.Mutex
	conn    net.Conn
	devices []*device
	want    map[int]bool // grab wanted per device while a client is connected
	grabbed map[int]bool
}

func (s *server) applyGrabsLocked() {
	for _, d := range s.devices {
		want := s.conn != nil && s.want[d.ID]
		if want == s.grabbed[d.ID] {
			continue
		}
		if err := d.setGrab(want); err != nil {
			log.Printf("grab %s=%v: %v", d.Role, want, err)
			continue
		}
		s.grabbed[d.ID] = want
		log.Printf("grab %s=%v", d.Role, want)
	}
}

func (s *server) send(rec []byte) {
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	if c == nil {
		return
	}
	if _, err := c.Write(rec); err != nil {
		s.drop(c, err)
	}
}

func (s *server) drop(c net.Conn, why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != c {
		return
	}
	log.Printf("client %s gone: %v", c.RemoteAddr(), why)
	c.Close()
	s.conn = nil
	s.applyGrabsLocked()
	keepAwake(false)
}

func (s *server) accept(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetNoDelay(true)
	}
	hello, _ := json.Marshal(map[string]any{"proto": 1, "record": recordSize, "devices": s.devices})
	if _, err := c.Write(append(hello, '\n')); err != nil {
		c.Close()
		return
	}
	s.mu.Lock()
	if old := s.conn; old != nil {
		log.Printf("replacing client %s", old.RemoteAddr())
		old.Close()
	}
	s.conn = c
	s.want = map[int]bool{}
	s.applyGrabsLocked()
	keepAwake(true) // under the lock, so a racing drop() can't be overtaken
	log.Printf("client %s connected", c.RemoteAddr())
	s.mu.Unlock()
	go s.readCommands(c)
}

func (s *server) readCommands(c net.Conn) {
	sc := bufio.NewScanner(c)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 3 && f[0] == "grab" {
			id := map[string]int{"pen": devPen, "touch": devTouch}[f[1]]
			s.mu.Lock()
			if s.conn == c {
				s.want[id] = f[2] == "1"
				s.applyGrabsLocked()
			}
			s.mu.Unlock()
		}
	}
	s.drop(c, fmt.Errorf("read: %v", sc.Err()))
}

// pump reads one input device and forwards records, flushing per SYN_REPORT.
func (s *server) pump(d *device) {
	buf := make([]byte, inputEventSize*64)
	out := make([]byte, 0, recordSize*64)
	for {
		n, err := d.f.Read(buf)
		if err != nil {
			log.Fatalf("%s: read: %v", d.Path, err)
		}
		for off := 0; off+inputEventSize <= n; off += inputEventSize {
			ev := buf[off : off+inputEventSize]
			typ := binary.LittleEndian.Uint16(ev[8:])
			code := binary.LittleEndian.Uint16(ev[10:])
			var rec [recordSize]byte
			rec[0] = byte(d.ID)
			binary.LittleEndian.PutUint16(rec[2:], typ)
			binary.LittleEndian.PutUint16(rec[4:], code)
			copy(rec[8:], ev[12:16])
			out = append(out, rec[:]...)
			if typ == evSyn && code == synReport {
				s.send(out)
				out = out[:0]
			}
		}
	}
}

func keepAwake(on bool) {
	v := "0"
	if on {
		v = "1"
	}
	if err := exec.Command("lipc-set-prop", "com.lab126.powerd", "preventScreenSaver", v).Run(); err != nil {
		log.Printf("preventScreenSaver=%s: %v", v, err)
	}
}

func firewall(port int, open bool) {
	rule := []string{"INPUT", "-p", "tcp", "--dport", fmt.Sprint(port), "-j", "ACCEPT"}
	if open {
		if exec.Command("iptables", append([]string{"-C"}, rule...)...).Run() == nil {
			return
		}
		if err := exec.Command("iptables", append([]string{"-I"}, rule...)...).Run(); err != nil {
			log.Printf("iptables open %d: %v", port, err)
		}
		return
	}
	exec.Command("iptables", append([]string{"-D"}, rule...)...).Run()
}

func main() {
	port := flag.Int("port", 8234, "TCP port to listen on")
	penName := flag.String("pen", "WacomDigitizer", "pen input device name")
	touchName := flag.String("touch", "pt_mt", "touchscreen input device name")
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	s := &server{want: map[int]bool{}, grabbed: map[int]bool{}}
	for _, spec := range []struct {
		id         int
		role, name string
	}{{devPen, "pen", *penName}, {devTouch, "touch", *touchName}} {
		d, err := openDevice(spec.id, spec.role, spec.name)
		if err != nil {
			if spec.id == devPen {
				log.Fatal(err)
			}
			log.Printf("%v (continuing without %s)", err, spec.role)
			continue
		}
		log.Printf("%s: %s (%s), %d axes", spec.role, d.Path, d.Name, len(d.Abs))
		s.devices = append(s.devices, d)
	}

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	firewall(*port, true)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sig
		s.mu.Lock()
		if s.conn != nil {
			s.conn.Close()
			s.conn = nil
		}
		s.applyGrabsLocked()
		s.mu.Unlock()
		keepAwake(false)
		firewall(*port, false)
		log.Print("bye")
		os.Exit(0)
	}()

	for _, d := range s.devices {
		go s.pump(d)
	}
	log.Printf("listening on :%d", *port)
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		s.accept(c)
	}
}

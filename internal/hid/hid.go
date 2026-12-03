// Package hid implements a USB HID pen digitizer as a FunctionFS function, so the
// Kindle Scribe shows up on the PC as a plain USB pen tablet (no host software).
//
// The FunctionFS instance must already be mounted (e.g. /dev/usb-ffs/hid); the
// configfs gadget around it is set up by kindle/hid-gadget.sh.
package hid

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"syscall"
)

const (
	descMagicV2  = 3 // FUNCTIONFS_DESCRIPTORS_MAGIC_V2
	stringsMagic = 2 // FUNCTIONFS_STRINGS_MAGIC
	hasFSDesc    = 1
	hasHSDesc    = 2

	evBind    = 0
	evUnbind  = 1
	evEnable  = 2
	evDisable = 3
	evSetup   = 4
	evSuspend = 5
	evResume  = 6

	PenReportID = 1
)

// PenGeometry is the digitizer's logical range and physical size.
type PenGeometry struct {
	XMax, YMax        int32   // logical
	WidthMM, HeightMM float64 // physical
	PressureMax       int32
	TiltMax           int32 // in 0.01 degree
}

func le16(v int) []byte { return []byte{byte(v), byte(v >> 8)} }

// ReportDescriptor returns a pen digitizer report descriptor (report ID 1):
// bits tip, barrel, eraser, invert, in-range; X, Y (u16); pressure (u16); tilt X/Y (s16).
func ReportDescriptor(g PenGeometry) []byte {
	var b bytes.Buffer
	w := func(p ...byte) { b.Write(p) }
	w16 := func(item byte, v int) { b.WriteByte(item); b.Write(le16(v)) } // 2-byte item
	w(0x05, 0x0D)                                                         // Usage Page (Digitizer)
	w(0x09, 0x02)                                                         // Usage (Pen)
	w(0xA1, 0x01)                                                         // Collection (Application)
	w(0x85, PenReportID)                                                  //   Report ID
	w(0x09, 0x20)                                                         //   Usage (Stylus)
	w(0xA1, 0x00)                                                         //   Collection (Physical)
	w(0x09, 0x42)                                                         //     Tip Switch
	w(0x09, 0x44)                                                         //     Barrel Switch
	w(0x09, 0x45)                                                         //     Eraser
	w(0x09, 0x3C)                                                         //     Invert
	w(0x09, 0x32)                                                         //     In Range
	w(0x15, 0x00, 0x25, 0x01, 0x75, 0x01, 0x95, 0x05)
	w(0x81, 0x02)             //     Input (Data,Var,Abs)
	w(0x95, 0x03, 0x81, 0x03) //     3 bits padding
	w(0x05, 0x01)             //     Usage Page (Generic Desktop)
	w(0x75, 0x10, 0x95, 0x01) //     16 bits x1
	w(0x55, 0x0E, 0x65, 0x11) //     Unit exponent -2, unit cm -> 0.1 mm
	w(0x15, 0x00, 0x35, 0x00) //     logical/physical min 0
	w(0x09, 0x30)             //     Usage (X)
	w16(0x26, int(g.XMax))    //    Logical Max
	w16(0x46, int(g.WidthMM*10))
	w(0x81, 0x02)
	w(0x09, 0x31) //                         Usage (Y)
	w16(0x26, int(g.YMax))
	w16(0x46, int(g.HeightMM*10))
	w(0x81, 0x02)
	w(0x05, 0x0D)             //     Usage Page (Digitizer)
	w(0x55, 0x00, 0x65, 0x00) //     no unit
	w(0x35, 0x00, 0x45, 0x00) //     physical = logical
	w(0x09, 0x30)             //     Tip Pressure
	w16(0x26, int(g.PressureMax))
	w(0x81, 0x02)
	w(0x09, 0x3D, 0x09, 0x3E) //            X Tilt, Y Tilt
	w16(0x16, int(-g.TiltMax))
	w16(0x26, int(g.TiltMax))
	w16(0x36, int(-g.TiltMax))
	w16(0x46, int(g.TiltMax))
	w(0x55, 0x0E, 0x65, 0x14) //            unit exponent -2, degrees
	w(0x95, 0x02, 0x81, 0x02)
	w(0xC0) //   End Collection
	w(0xC0) // End Collection
	return b.Bytes()
}

// PenState is one pen sample.
type PenState struct {
	InRange, Tip, Barrel, Eraser bool
	X, Y, Pressure, TiltX, TiltY int32
}

// PenReport encodes a pen state as an input report.
func PenReport(s PenState) []byte {
	var bits byte
	set := func(on bool, bit uint) {
		if on {
			bits |= 1 << bit
		}
	}
	set(s.Tip, 0)
	set(s.Barrel, 1)
	set(s.Eraser && s.Tip, 2) // eraser "tip"
	set(s.Eraser, 3)          // invert: eraser end in range
	set(s.InRange, 4)
	r := make([]byte, 12)
	r[0], r[1] = PenReportID, bits
	binary.LittleEndian.PutUint16(r[2:], uint16(s.X))
	binary.LittleEndian.PutUint16(r[4:], uint16(s.Y))
	binary.LittleEndian.PutUint16(r[6:], uint16(s.Pressure))
	binary.LittleEndian.PutUint16(r[8:], uint16(int16(s.TiltX)))
	binary.LittleEndian.PutUint16(r[10:], uint16(int16(s.TiltY)))
	return r
}

func functionfsDescriptors(reportLen int) []byte {
	intf := []byte{9, 4, 0, 0, 1, 3, 0, 0, 1} // interface 0, 1 endpoint, class HID, iInterface 1
	hidDesc := append([]byte{9, 0x21, 0x11, 0x01, 0, 1, 0x22}, le16(reportLen)...)
	epFS := []byte{7, 5, 0x81, 3, 64, 0, 1} // EP1 IN, interrupt, 64 bytes, 1 ms
	epHS := []byte{7, 5, 0x81, 3, 64, 0, 4} // high speed: 2^(4-1) * 125 us = 1 ms
	var descs bytes.Buffer
	descs.Write(intf)
	descs.Write(hidDesc)
	descs.Write(epFS)
	descs.Write(intf)
	descs.Write(hidDesc)
	descs.Write(epHS)
	hdr := make([]byte, 20)
	binary.LittleEndian.PutUint32(hdr[0:], descMagicV2)
	binary.LittleEndian.PutUint32(hdr[4:], uint32(20+descs.Len()))
	binary.LittleEndian.PutUint32(hdr[8:], hasFSDesc|hasHSDesc)
	binary.LittleEndian.PutUint32(hdr[12:], 3) // fs_count
	binary.LittleEndian.PutUint32(hdr[16:], 3) // hs_count
	return append(hdr, descs.Bytes()...)
}

func functionfsStrings(name string) []byte {
	body := append([]byte{0x09, 0x04}, append([]byte(name), 0)...) // lang 0x0409
	hdr := make([]byte, 16)
	binary.LittleEndian.PutUint32(hdr[0:], stringsMagic)
	binary.LittleEndian.PutUint32(hdr[4:], uint32(16+len(body)))
	binary.LittleEndian.PutUint32(hdr[8:], 1)  // str_count
	binary.LittleEndian.PutUint32(hdr[12:], 1) // lang_count
	return append(hdr, body...)
}

// Function is a running HID FunctionFS function.
//
// The endpoints are raw fds, never os.File: Go would register them with its
// epoll, and on this kernel (4.9) a blocking ep0 read holds the FunctionFS mutex
// that ep0's poll() waits for while holding epoll's lock. Any later epoll_ctl
// (opening a pipe for exec, a new fd) then hangs the whole process. Raw blocking
// syscalls just park their own thread. Control transfers also need real 0-byte
// reads/writes, which os.File skips.
type Function struct {
	fd0, fd1 int
	zero     [1]byte
	report   []byte
	mu       sync.Mutex
	enabled  bool
	suspend  bool
	feature  map[uint16][]byte // feature reports the host set, by wValue
	Log      func(string)
	// OnActive is called (from its own goroutine) when the host starts or stops
	// using the function: configured and not suspended.
	OnActive func(active bool)
}

func (f *Function) logf(format string, a ...any) {
	if f.Log != nil {
		f.Log(fmt.Sprintf(format, a...))
	} else {
		log.Printf(format, a...)
	}
}

// Open writes descriptors to <dir>/ep0, opens ep1 and starts serving ep0 events.
// After Open returns, the gadget can be bound to the UDC.
func Open(dir, name string, reportDesc []byte) (*Function, error) {
	fd0, err := syscall.Open(filepath.Join(dir, "ep0"), syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open ep0: %w", err)
	}
	if _, err := syscall.Write(fd0, functionfsDescriptors(len(reportDesc))); err != nil {
		syscall.Close(fd0)
		return nil, fmt.Errorf("writing descriptors: %w", err)
	}
	if _, err := syscall.Write(fd0, functionfsStrings(name)); err != nil {
		syscall.Close(fd0)
		return nil, fmt.Errorf("writing strings: %w", err)
	}
	fd1, err := syscall.Open(filepath.Join(dir, "ep1"), syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		syscall.Close(fd0)
		return nil, fmt.Errorf("open ep1: %w", err)
	}
	f := &Function{fd0: fd0, fd1: fd1, report: reportDesc, feature: map[uint16][]byte{}}
	go f.serveEP0()
	return f, nil
}

// SetFeature sets the initial value of a feature report (id = report ID); the
// host reads it with GET_REPORT.
func (f *Function) SetFeature(id byte, data []byte) {
	f.mu.Lock()
	f.feature[0x0300|uint16(id)] = append([]byte{id}, data...)
	f.mu.Unlock()
}

// Enabled reports whether the host has configured the function.
func (f *Function) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled
}

// setState updates enabled/suspended and reports changes of "active".
func (f *Function) setState(enabled, suspend *bool) {
	f.mu.Lock()
	was := f.enabled && !f.suspend
	if enabled != nil {
		f.enabled = *enabled
	}
	if suspend != nil {
		f.suspend = *suspend
	}
	now := f.enabled && !f.suspend
	f.mu.Unlock()
	if now != was && f.OnActive != nil {
		go f.OnActive(now)
	}
}

// Send writes one input report (blocks until the host polls; drops if disabled).
func (f *Function) Send(report []byte) error {
	if !f.Enabled() {
		return nil
	}
	_, err := syscall.Write(f.fd1, report)
	if err == syscall.ESHUTDOWN || err == syscall.EINTR {
		return nil // host went away mid-write
	}
	return err
}

func (f *Function) serveEP0() {
	buf := make([]byte, 12*4) // struct usb_functionfs_event is 12 bytes
	for {
		n, err := syscall.Read(f.fd0, buf)
		if err == syscall.EINTR || err == syscall.EAGAIN || (err == nil && n == 0) {
			continue
		}
		if err != nil {
			f.logf("hid ep0: %v", err)
			return
		}
		for off := 0; off+12 <= n; off += 12 {
			ev := buf[off : off+12]
			switch ev[8] {
			case evBind:
				f.logf("hid: bind")
			case evUnbind:
				f.logf("hid: unbind")
			case evEnable:
				t, no := true, false
				f.setState(&t, &no)
				f.logf("hid: enabled by host")
			case evDisable:
				no := false
				f.setState(&no, nil)
				f.logf("hid: disabled")
			case evSuspend:
				t := true
				f.setState(nil, &t)
				f.logf("hid: suspended")
			case evResume:
				no := false
				f.setState(nil, &no)
				f.logf("hid: resumed")
			case evSetup:
				f.setup(ev[:8])
			}
		}
	}
}

// ack completes a no-data OUT control request: a zero-length read on ep0.
func (f *Function) ack() {
	if _, err := syscall.Read(f.fd0, f.zero[:0]); err != nil {
		f.logf("hid: ack: %v", err)
	}
}

func (f *Function) setup(req []byte) {
	reqType, request := req[0], req[1]
	wValue := binary.LittleEndian.Uint16(req[2:])
	wLength := int(binary.LittleEndian.Uint16(req[6:]))
	in := reqType&0x80 != 0
	switch {
	case reqType == 0x81 && request == 0x06 && wValue>>8 == 0x22: // GET_DESCRIPTOR(Report)
		d := f.report
		if len(d) > wLength {
			d = d[:wLength]
		}
		if _, err := syscall.Write(f.fd0, d); err != nil {
			f.logf("hid: report descriptor write: %v", err)
		}
		return
	case reqType == 0x21 && (request == 0x0A || request == 0x0B) && wLength == 0: // SET_IDLE, SET_PROTOCOL
		f.ack()
		return
	case reqType == 0x21 && request == 0x09 && wLength > 0: // SET_REPORT: read the data stage
		d := make([]byte, wLength)
		n, err := syscall.Read(f.fd0, d)
		if err != nil {
			f.logf("hid: set_report: %v", err)
			return
		}
		if wValue>>8 == 3 { // feature
			f.mu.Lock()
			f.feature[wValue] = d[:n]
			f.mu.Unlock()
			f.logf("hid: host set feature %#x = % x", wValue, d[:n])
		}
		return
	case reqType == 0xA1 && request == 0x01 && wValue>>8 == 3: // GET_REPORT(feature)
		f.mu.Lock()
		d, ok := f.feature[wValue]
		f.mu.Unlock()
		if !ok {
			d = []byte{byte(wValue), 0}
		}
		if len(d) > wLength {
			d = d[:wLength]
		}
		if _, err := syscall.Write(f.fd0, d); err != nil {
			f.logf("hid: get_report: %v", err)
		}
		f.logf("hid: host read feature %#x = % x", wValue, d)
		return
	}
	f.logf("hid: stalling setup type=%#x req=%#x value=%#x len=%d", reqType, request, wValue, wLength)
	// stall = a transfer in the wrong direction. Raw syscalls: os.File skips 0-byte I/O.
	if in {
		syscall.Read(f.fd0, f.zero[:0])
	} else {
		syscall.Write(f.fd0, f.zero[:0])
	}
}

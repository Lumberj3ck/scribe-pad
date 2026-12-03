// Package uinput creates virtual Linux input devices through /dev/uinput.
package uinput

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"unsafe"
)

// Event types and codes (linux/input-event-codes.h) used by scribe-pad.
const (
	EvSyn uint16 = 0x00
	EvKey uint16 = 0x01
	EvRel uint16 = 0x02
	EvAbs uint16 = 0x03

	SynReport uint16 = 0

	KeyLeftCtrl uint16 = 29
	KeyZ        uint16 = 44
	BtnLeft     uint16 = 0x110
	BtnRight    uint16 = 0x111
	BtnMiddle   uint16 = 0x112
	BtnToolPen  uint16 = 0x140
	BtnToolRub  uint16 = 0x141
	BtnTouch    uint16 = 0x14A
	BtnStylus   uint16 = 0x14B
	BtnStylus2  uint16 = 0x14C

	RelX           uint16 = 0x00
	RelY           uint16 = 0x01
	RelHWheel      uint16 = 0x06
	RelWheel       uint16 = 0x08
	RelWheelHiRes  uint16 = 0x0B
	RelHWheelHiRes uint16 = 0x0C

	AbsX           uint16 = 0x00
	AbsY           uint16 = 0x01
	AbsPressure    uint16 = 0x18
	AbsDistance    uint16 = 0x19
	AbsTiltX       uint16 = 0x1A
	AbsTiltY       uint16 = 0x1B
	AbsMTSlot      uint16 = 0x2F
	AbsMTMajor     uint16 = 0x30
	AbsMTPositionX uint16 = 0x35
	AbsMTPositionY uint16 = 0x36
	AbsMTTracking  uint16 = 0x39

	busVirtual = 0x06
)

// ioctls (linux/uinput.h), asm-generic encoding.
const (
	uiDevCreate  = 0x5501
	uiDevDestroy = 0x5502
	uiDevSetup   = 0x405C5503 // _IOW('U', 3, struct uinput_setup)     92 bytes
	uiAbsSetup   = 0x401C5504 // _IOW('U', 4, struct uinput_abs_setup) 28 bytes
	uiSetEvBit   = 0x40045564
	uiSetKeyBit  = 0x40045565
	uiSetRelBit  = 0x40045566
	uiSetAbsBit  = 0x40045567
)

const eventSize = 24 // struct input_event on 64-bit: timeval{i64,i64} + u16 + u16 + i32

// Axis describes one absolute axis.
type Axis struct {
	Code          uint16
	Min, Max, Res int32
}

// Config describes a virtual device.
type Config struct {
	Name            string
	Vendor, Product uint16
	Keys, Rels      []uint16
	Abs             []Axis
}

// Device is a created virtual device. Emit buffers events; Sync appends
// SYN_REPORT and writes the frame.
type Device struct {
	fd  int
	buf []byte
}

func ioctl(fd int, req, arg uintptr) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, arg); e != 0 {
		return e
	}
	return nil
}

// Create opens /dev/uinput and creates the device.
func Create(c Config) (*Device, error) {
	fd, err := syscall.Open("/dev/uinput", syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/uinput: %w (need rw access, e.g. via the uaccess ACL)", err)
	}
	fail := func(what string, err error) (*Device, error) {
		syscall.Close(fd)
		return nil, fmt.Errorf("uinput %s: %w", what, err)
	}
	evs := []uint16{EvSyn}
	if len(c.Keys) > 0 {
		evs = append(evs, EvKey)
	}
	if len(c.Rels) > 0 {
		evs = append(evs, EvRel)
	}
	if len(c.Abs) > 0 {
		evs = append(evs, EvAbs)
	}
	for _, ev := range evs {
		if err := ioctl(fd, uiSetEvBit, uintptr(ev)); err != nil {
			return fail("UI_SET_EVBIT", err)
		}
	}
	for _, k := range c.Keys {
		if err := ioctl(fd, uiSetKeyBit, uintptr(k)); err != nil {
			return fail("UI_SET_KEYBIT", err)
		}
	}
	for _, r := range c.Rels {
		if err := ioctl(fd, uiSetRelBit, uintptr(r)); err != nil {
			return fail("UI_SET_RELBIT", err)
		}
	}
	for _, a := range c.Abs {
		if err := ioctl(fd, uiSetAbsBit, uintptr(a.Code)); err != nil {
			return fail("UI_SET_ABSBIT", err)
		}
		// struct uinput_abs_setup { u16 code; (pad); struct input_absinfo {value,min,max,fuzz,flat,resolution} }
		var b [28]byte
		binary.LittleEndian.PutUint16(b[0:], a.Code)
		for i, v := range []int32{0, a.Min, a.Max, 0, 0, a.Res} {
			binary.LittleEndian.PutUint32(b[4+4*i:], uint32(v))
		}
		if err := ioctl(fd, uiAbsSetup, uintptr(unsafe.Pointer(&b[0]))); err != nil {
			return fail("UI_ABS_SETUP", err)
		}
	}
	// struct uinput_setup { struct input_id {bustype,vendor,product,version}; char name[80]; u32 ff_effects_max }
	var s [92]byte
	binary.LittleEndian.PutUint16(s[0:], busVirtual)
	binary.LittleEndian.PutUint16(s[2:], c.Vendor)
	binary.LittleEndian.PutUint16(s[4:], c.Product)
	binary.LittleEndian.PutUint16(s[6:], 1)
	copy(s[8:87], c.Name)
	if err := ioctl(fd, uiDevSetup, uintptr(unsafe.Pointer(&s[0]))); err != nil {
		return fail("UI_DEV_SETUP", err)
	}
	if err := ioctl(fd, uiDevCreate, 0); err != nil {
		return fail("UI_DEV_CREATE", err)
	}
	return &Device{fd: fd}, nil
}

// Emit buffers one event; the kernel stamps the time.
func (d *Device) Emit(typ, code uint16, value int32) {
	var e [eventSize]byte
	binary.LittleEndian.PutUint16(e[16:], typ)
	binary.LittleEndian.PutUint16(e[18:], code)
	binary.LittleEndian.PutUint32(e[20:], uint32(value))
	d.buf = append(d.buf, e[:]...)
}

// Sync appends SYN_REPORT and writes the buffered frame.
func (d *Device) Sync() error {
	d.Emit(EvSyn, SynReport, 0)
	_, err := syscall.Write(d.fd, d.buf)
	d.buf = d.buf[:0]
	return err
}

// Close destroys the device.
func (d *Device) Close() error {
	ioctl(d.fd, uiDevDestroy, 0)
	return syscall.Close(d.fd)
}

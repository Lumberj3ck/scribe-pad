// scribe-hid (spike): serve a USB HID pen digitizer through FunctionFS on the
// Kindle. With -fake it draws circles so the host side can be verified without
// touching the pen. Run by kindle/hid-gadget.sh before the gadget is bound.
package main

import (
	"flag"
	"log"
	"math"
	"os"
	"time"

	"scribe-pad/internal/hid"
	"scribe-pad/internal/mapping"
)

func main() {
	dir := flag.String("ffs", "/dev/usb-ffs/hid", "mounted FunctionFS instance")
	fake := flag.Bool("fake", false, "hover the cursor in circles instead of reading the pen")
	fakeFor := flag.Duration("fake-for", 8*time.Second, "how long -fake hovers before leaving range")
	ready := flag.String("ready", "", "file to create once descriptors are written")
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	geo := hid.PenGeometry{
		XMax: mapping.XMax, YMax: mapping.YMax,
		WidthMM: mapping.XMax / mapping.Res, HeightMM: mapping.YMax / mapping.Res,
		PressureMax: 4095, TiltMax: 9000,
	}
	fn, err := hid.Open(*dir, "Kindle Scribe Pen", hid.ReportDescriptor(geo))
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("hid function ready on %s", *dir)
	if *ready != "" {
		os.WriteFile(*ready, nil, 0o644)
	}
	if !*fake {
		select {}
	}
	var t0 time.Time
	tick := time.NewTicker(10 * time.Millisecond)
	for range tick.C {
		if !fn.Enabled() {
			continue
		}
		if t0.IsZero() {
			t0 = time.Now()
			log.Printf("fake: hovering for %v", *fakeFor)
		}
		if time.Since(t0) > *fakeFor {
			fn.Send(hid.PenReport(hid.PenState{})) // out of range: release the cursor
			log.Printf("fake: done")
			select {}
		}
		t := time.Since(t0).Seconds()
		// hover only (never presses, so nothing on the host gets clicked): a circle every 2 s
		a := math.Mod(t, 2) / 2 * 2 * math.Pi
		s := hid.PenState{
			InRange: true,
			X:       int32(mapping.XMax/2 + 2000*math.Cos(a)),
			Y:       int32(mapping.YMax/2 + 2000*math.Sin(a)),
		}
		if err := fn.Send(hid.PenReport(s)); err != nil {
			log.Printf("send: %v", err)
		}
	}
}

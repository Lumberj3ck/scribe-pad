package main

import (
	"log"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"scribe-pad/internal/gestures"
	"scribe-pad/internal/hid"
)

// notebookApp is the appmgrd app that shows an open notebook (fw 5.20).
const notebookApp = "app://com.lab126.notebookappmanager"

// pad decides when the Kindle acts as the PC's tablet: only while a PC has the
// HID function active AND the pad notebook is in front. Everywhere else the
// Kindle works normally: nothing is sent to the PC and nothing is grabbed.
type pad struct {
	mu       sync.Mutex // guards g and the transitions
	g        *gestures.Gestures
	touch    *os.File // nil: no gestures
	send     func([]byte)
	notebook string // NotebookId of the pad notebook; "" = any notebook

	host    atomic.Bool // PC has the function active
	on      atomic.Bool // reports flow, touch grabbed
	inPad   bool
	verbose bool
}

// push forwards a report only while the pad is on.
func (p *pad) push(r []byte) {
	if p.on.Load() {
		p.send(r)
	}
}

func (p *pad) setHost(active bool) {
	log.Printf("host active: %v", active)
	p.host.Store(active)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !active {
		p.inPad = false // re-detected when a PC comes back
	}
	p.updateLocked()
}

func (p *pad) setInPad(in bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if in != p.inPad {
		log.Printf("pad notebook in front: %v", in)
	}
	p.inPad = in
	p.updateLocked()
}

func (p *pad) updateLocked() {
	want := p.host.Load() && p.inPad
	if want == p.on.Load() {
		return
	}
	if !want {
		if p.g != nil {
			p.g.Close() // release Ctrl while reports still flow
		}
		p.send(hid.PenReport(hid.PenState{})) // pen out of range on the PC
		p.on.Store(false)
	} else {
		p.on.Store(true)
		if p.g != nil {
			p.g.Close()
		}
	}
	if p.touch != nil {
		if err := grab(p.touch, want); err != nil {
			log.Printf("touch grab %v: %v", want, err)
		}
	}
	keepAwake(want)
	log.Printf("pad %s", map[bool]string{true: "ON (pen + gestures to PC, touch grabbed)", false: "off (Kindle works normally)"}[want])
}

// watch polls which app is in front while a PC is connected.
func (p *pad) watch(every time.Duration) {
	for {
		time.Sleep(every)
		if !p.host.Load() {
			continue
		}
		out, err := exec.Command("lipc-get-prop", "com.lab126.appmgrd", "activeContext").Output()
		if err != nil {
			continue
		}
		p.setInPad(isPadNotebook(strings.TrimSpace(string(out)), p.notebook))
	}
}

// isPadNotebook reports whether an appmgrd activeContext such as
// ":2:app://com.lab126.notebookappmanager?ActionType=Open&NotebookId=c50a…&NotebookName=…"
// shows the pad notebook (any notebook if id is "").
func isPadNotebook(ctx, id string) bool {
	i := strings.Index(ctx, "app://")
	if i < 0 {
		return false
	}
	app, query, _ := strings.Cut(ctx[i:], "?")
	if app != notebookApp {
		return false
	}
	if id == "" {
		return true
	}
	q, err := url.ParseQuery(query)
	return err == nil && strings.EqualFold(q.Get("NotebookId"), id)
}

// readNotebook reads the pad notebook id from a file ("" if missing).
func readNotebook(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

//go:build linux || windows

package viewerapp

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/aleynikovich/remoter/internal/h264"
	"github.com/aleynikovich/remoter/internal/lan"
	"github.com/aleynikovich/remoter/internal/protocol"
	"github.com/aleynikovich/remoter/internal/stream"
	"github.com/aleynikovich/remoter/internal/viewer"
)

const (
	modeNone = iota
	modeTiles
	modeVideo
)

// scancodes the viewer itself looks at.
const (
	scF5       = 62
	scDown     = 81
	scUp       = 82
	scEnter    = 40
	scEscape   = 41
	scBack     = 42
	scTab      = 43
	scPageUp   = 75
	scPageDown = 78
	scKPEnter  = 88
	scV        = 25
	scD        = 7
	scQ        = 20
	scM        = 16
	scI        = 12
)

// qualities are the picture settings Ctrl+Alt+Q steps through: auto, or a
// fixed share of the full resolution.
var qualities = []string{"auto", "100", "90", "80", "70", "60", "50", "40"}

// SDL's system cursors for the CSS cursor names the host sends.
var systemCursors = map[string]int32{
	"default": 0, "text": 1, "wait": 2, "crosshair": 3, "progress": 4,
	"nwse-resize": 5, "nesw-resize": 6, "ew-resize": 7, "ns-resize": 8,
	"move": 9, "not-allowed": 10, "pointer": 11, "help": 0,
}

type app struct {
	win, ren    uintptr
	wakeType    uint32
	woken       atomic.Bool
	quit        bool
	update      *atomic.Bool // a newer version is installed and waits for a restart
	updateShown bool

	cfg     viewer.Config
	cfgPath string
	form    *form
	list    *deviceList
	manual  bool // the address form is showing instead of the device list
	formTex uintptr

	scans    chan scanResult
	scanning bool
	lastScan time.Time

	client    *viewer.Client
	cancel    context.CancelFunc
	connected bool
	server    string

	newDec    func() (videoDecoder, error) // nil when H.264 is unavailable
	dec       videoDecoder
	lastIDR   time.Time
	needKey   bool // frames before the first key frame cannot be decoded
	mode      int
	videoTex  uintptr
	videoSize image.Point
	// patchTex holds the host's lossless patches over still areas of the
	// video (full colour, where video has half); 0 while there are none.
	patchTex  uintptr
	patchSize image.Point
	tileTex   uintptr
	tileSize  image.Point
	acks      []uint32

	captured bool
	held     map[string]string // key codes down on the remote, and their key
	buttons  map[int]bool
	swallow  map[int32]bool // scancodes whose key-up belongs to a viewer shortcut
	mouse    [2]float64     // last pointer position, window units
	moved    bool
	dst      image.Rectangle // where the remote screen is drawn, output pixels
	scale    float64         // output pixels per window unit

	cursors  map[string]uintptr
	clip     string // clipboard text both sides already have
	displays int
	allShown bool   // the host can show every display at once, as display number displays
	noVideo  string // why the host sends JPEG instead of H.264, if it says
	display  int
	sizes    []protocol.Size  // each display's size, then all of them together
	region   *protocol.Region // the part of the display the host shows, nil for all

	drawing  bool       // the user is dragging out an area for a virtual monitor
	dragging bool       // the mouse button is down while drawing
	dragFrom [2]float64 // where the drag started and is now, 0..1 of the picture
	dragTo   [2]float64
	zoomed   bool       // the picture is drawn zoomed, see placePicture
	zoomSrc  [4]float64 // the part of the picture shown, in its pixels
	picSize  image.Point

	notice      string
	noticeUntil time.Time
	noticeTex   uintptr
	noticeSize  image.Point

	frames, bytes int
	statsAt       time.Time
	times         timings
	history       []statSecond // the last minute, for diagnostics
	diagAsked     time.Time    // when a diagnostics report was asked for; zero if not
	bar           toolbar
	yuvMode       int32       // SDL's YUV conversion, from the stream's SPS
	colorInfo     string      // what the SPS says, for diagnostics
	dropped       []string    // files dropped on the window, until the drop ends
	jobs          chan func() // work for the window's thread, see later
	diagHost      *string     // the host's report, waiting for the link test
	linkTest      chan string // the link test's result line
	linkResult    string
	saver         bool        // data saver asked of the host
	hostSaver     bool        // whether the host says data saver is on
	saverAsked    bool        // a metered connection was offered data saver this session
	meteredAt     time.Time   // when the connection was last checked for metering
	sessionBytes  int64       // received this session, for data saver's counter
	quality       string      // what the host says it uses
	qualityScale  int         // percent of full resolution video is sent at
	out           image.Point // renderer output size
	title         string
	dirty         bool
}

func newApp(cfg viewer.Config, cfgPath string, fullscreen bool, newDec func() (videoDecoder, error), update *atomic.Bool) (*app, error) {
	sdl.SetHint("SDL_VIDEO_WAYLAND_WMCLASS", "remoter-viewer")
	sdl.SetHint("SDL_VIDEO_X11_WMCLASS", "remoter-viewer")
	sdl.SetHint("SDL_APP_NAME", "Remoter")
	sdl.SetHint("SDL_MOUSE_FOCUS_CLICKTHROUGH", "1")
	sdl.SetHint("SDL_RENDER_SCALE_QUALITY", "linear")
	// The remote screen is drawn on every frame; keeping the compositor
	// from waiting on vblank saves up to a frame of delay.
	sdl.SetHint("SDL_RENDER_VSYNC", "0")
	sdl.SetHint("SDL_VIDEO_ALLOW_SCREENSAVER", "1")
	// Sharp on scaled Windows displays, with window sizes in scaled units
	// like on Wayland and macOS.
	sdl.SetHint("SDL_WINDOWS_DPI_AWARENESS", "permonitorv2")
	sdl.SetHint("SDL_WINDOWS_DPI_SCALING", "1")
	// Native Wayland, not XWayland: it is what lets Hyprland, Sway, GNOME
	// and KDE hand the viewer their shortcuts (keyboard-shortcuts-inhibit)
	// and keep the pointer in the window (pointer-constraints). SDL 2 still
	// picks X11 first on its own.
	if os.Getenv("WAYLAND_DISPLAY") != "" && os.Getenv("SDL_VIDEODRIVER") == "" {
		sdl.SetHint("SDL_VIDEODRIVER", "wayland")
		if sdl.Init(sdlInitVideo) != 0 {
			log.Printf("Wayland: %s; trying X11", sdl.GetError())
			sdl.SetHint("SDL_VIDEODRIVER", "")
		}
	}
	if sdl.GetCurrentVideoDriver() == "" && sdl.Init(sdlInitVideo) != 0 {
		return nil, fmt.Errorf("start SDL: %s", sdl.GetError())
	}
	log.Printf("display: %s", sdl.GetCurrentVideoDriver())
	flags := sdlWindowResizable | highDPIFlag()
	if fullscreen {
		flags |= sdlWindowFullscreenDesktop
	}
	win := sdl.CreateWindow("Remoter", sdlWindowPosCentered, sdlWindowPosCentered, 1280, 800, flags)
	if win == 0 {
		return nil, fmt.Errorf("open window: %s", sdl.GetError())
	}
	sdl.SetWindowMinimumSize(win, 480, 360)
	ren := sdl.CreateRenderer(win, -1, sdlRendererAccelerated)
	if ren == 0 {
		return nil, fmt.Errorf("start renderer: %s", sdl.GetError())
	}
	// The host's encoder marks its video BT.601; SDL would otherwise pick
	// BT.709 for HD sizes and shift the colours.
	sdl.SetYUVConversionMode(sdlYUVBT601)
	sdl.SetRenderDrawBlendMode(ren, sdlBlendBlend)

	a := &app{
		win: win, ren: ren,
		wakeType: sdl.RegisterEvents(1),
		update:   update,
		cfg:      cfg, cfgPath: cfgPath,
		form:    newForm(cfg.Server, cfg.ID, cfg.Password),
		list:    &deviceList{},
		scans:   make(chan scanResult, 4),
		newDec:  newDec,
		held:    map[string]string{},
		buttons: map[int]bool{},
		swallow: map[int32]bool{},
		cursors: map[string]uintptr{},
		jobs:    make(chan func(), 64),
		scale:   1,
		dirty:   true,
		yuvMode: sdlYUVBT601,
	}
	sdl.StartTextInput()
	a.scan()
	return a, nil
}

// wakeUp interrupts the event wait; the client calls it for every event.
func (a *app) wakeUp() {
	if a.woken.Swap(true) {
		return
	}
	var ev sdlEvent
	*(*uint32)(unsafe.Pointer(&ev[0])) = a.wakeType
	sdl.PushEvent(&ev)
}

// run shows the window until it is closed. It reports whether the viewer
// should restart into an update.
func (a *app) run() bool {
	var ev sdlEvent
	for !a.quit {
		if sdl.WaitEventTimeout(&ev, 250) != 0 {
			a.handle(&ev)
			for sdl.PollEvent(&ev) != 0 {
				a.handle(&ev)
			}
		}
		a.woken.Store(false)
		a.drainClient()
		a.drainScans()
		a.drainJobs()
		a.flushMove()
		a.tick()
		if a.dirty {
			a.render()
		}
		if a.client != nil {
			for _, seq := range a.acks {
				a.client.Ack(seq)
			}
		}
		a.acks = a.acks[:0]
		if a.client == nil && a.update.Load() {
			sdl.Quit()
			return true
		}
	}
	a.disconnect("")
	sdl.Quit()
	return false
}

func (a *app) handle(ev *sdlEvent) {
	switch ev.typ() {
	case sdlQuit:
		a.quit = true
	case sdlWindowEvent:
		switch ev.u8(12) {
		case sdlWindowEventFocusLost:
			a.releaseHeld()
		case sdlWindowEventFocusGained:
			a.syncClipboard()
		}
		a.dirty = true
	case sdlRenderReset, sdlRenderReset + 1:
		// Textures may be gone with the GPU context; start from a full frame.
		a.videoTex, a.tileTex, a.formTex, a.noticeTex, a.patchTex = 0, 0, 0, 0, 0
		a.videoSize, a.tileSize, a.patchSize = image.Point{}, image.Point{}, image.Point{}
		a.mode = modeNone
		if a.connected {
			a.client.Refresh(a.dec != nil)
		}
		a.dirty = true
	case sdlKeyDown, sdlKeyUp:
		if a.client != nil {
			a.sessionKey(ev, ev.typ() == sdlKeyDown)
		} else if ev.typ() == sdlKeyDown && a.manual {
			a.formKey(ev)
		} else if ev.typ() == sdlKeyDown {
			a.listKey(ev)
		}
	case sdlTextInput:
		if a.client == nil && a.manual && a.form.focus < 3 {
			text := ev[12:44]
			if i := bytes.IndexByte(text, 0); i >= 0 {
				text = text[:i]
			}
			a.form.values[a.form.focus] += string(text)
			a.formChanged()
		}
	case sdlMouseMotion:
		a.mouse = [2]float64{float64(ev.i32(20)), float64(ev.i32(24))}
		onBar := a.toolbarMotion()
		if a.drawing {
			if a.dragging {
				a.dragTo[0], a.dragTo[1] = a.remotePoint()
				a.dirty = true
			}
			return
		}
		a.moved = a.connected && !onBar
		if a.cfg.Zoom && a.connected {
			a.dirty = true // the zoomed view follows the pointer
		}
	case sdlMouseButtonDown, sdlMouseButtonUp:
		a.mouse = [2]float64{float64(ev.i32(20)), float64(ev.i32(24))}
		down := ev.typ() == sdlMouseButtonDown
		// A release of a button held on the remote always goes there, even
		// over the toolbar; otherwise the remote keeps the button down and
		// the window that got the press captures every later click.
		if !down && a.remoteHolds(int(ev.u8(16))) {
			a.mouseButton(int(ev.u8(16)), false)
			return
		}
		if a.client != nil && a.toolbarClick(down) {
			return
		}
		if a.drawing {
			if ev.u8(16) == 1 {
				a.drawButton(ev.typ() == sdlMouseButtonDown)
			}
			return
		}
		a.mouseButton(int(ev.u8(16)), ev.typ() == sdlMouseButtonDown)
	case sdlDropFile:
		p := uintptr(*(*uint64)(unsafe.Pointer(&ev[8])))
		if p == 0 {
			return
		}
		path := goString(p)
		sdl.Free(p)
		a.dropped = append(a.dropped, path)
	case sdlDropComplete:
		if a.connected {
			a.sendFiles(a.dropped)
		} else if len(a.dropped) > 0 {
			a.showNotice("Connect to a computer first, then drop files on the window to send them", 5*time.Second)
		}
		a.dropped = nil
	case sdlMouseWheel:
		if !a.connected {
			return
		}
		y := float64(ev.f32(32)) // precise, for touchpads; SDL 2.0.18+
		if y == 0 {
			y = float64(ev.i32(20))
		}
		if ev.u32(24) == sdlMouseWheelFlipped {
			y = -y
		}
		// The host expects browser units: about 100 per notch, down positive.
		a.flushMove()
		x, yy := a.remotePoint()
		a.client.Input(protocol.Input{Kind: "wheel", X: x, Y: yy, DeltaY: -y * 100})
	case sdlClipboardUpdate:
		a.syncClipboard()
	}
}

// ---- connect screen ----

func (a *app) formChanged() {
	a.form.status, a.form.err = "", false
	a.dirty = true
}

func (a *app) formKey(ev *sdlEvent) {
	sc, mod := ev.i32(16), ev.u16(24)
	f := a.form
	switch {
	case sc == scTab && mod&kmodShift != 0:
		f.focus = (f.focus + 3) % 4
	case sc == scTab:
		f.focus = (f.focus + 1) % 4
	case sc == scEnter || sc == scKPEnter:
		a.connect()
	case sc == scEscape:
		a.manual = false
		a.lastScan = time.Time{} // look again now
	case sc == scBack && f.focus < 3:
		v := f.values[f.focus]
		_, size := utf8.DecodeLastRuneInString(v)
		f.values[f.focus] = v[:len(v)-size]
	case sc == scV && mod&kmodCtrl != 0 && f.focus < 3:
		f.values[f.focus] += clipboardText()
	default:
		return
	}
	a.formChanged()
}

func (a *app) formClick(x, y int) {
	p := image.Pt(int(float64(x)*a.scale), int(float64(y)*a.scale))
	if !a.manual {
		for i, r := range a.list.hit {
			if p.In(r) && a.list.usable(i) {
				a.list.selected = i
				a.openSelected()
				return
			}
		}
		return
	}
	for i, r := range a.form.hit {
		if p.In(r) {
			a.form.focus = i
			a.formChanged()
			if i == 3 {
				a.connect()
			}
			return
		}
	}
}

// ---- device list ----

// scanResult is a look at the tailnet: first the bare list, then (probed)
// with what runs on each device and what answered on the home network.
type scanResult struct {
	devices []viewer.Device
	probed  bool
	err     error
}

// scan looks for devices in the background.
func (a *app) scan() {
	if a.scanning {
		return
	}
	a.scanning, a.lastScan = true, time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		home := make(chan []lan.Answer, 1)
		go func() { home <- viewer.HomeDevices(ctx) }()
		ds, err := viewer.TailnetDevices(ctx)
		if err != nil {
			// Without Tailscale, the home network may still have some.
			if hs := viewer.MergeHome(nil, <-home); len(hs) > 0 {
				a.scans <- scanResult{devices: hs, probed: true}
			} else {
				a.scans <- scanResult{err: err, probed: true}
			}
		} else {
			a.scans <- scanResult{devices: slices.Clone(ds)}
			a.wakeUp()
			ds = viewer.ProbeDevices(ctx, ds)
			a.scans <- scanResult{devices: viewer.MergeHome(ds, <-home), probed: true}
		}
		a.wakeUp()
	}()
}

func (a *app) drainScans() {
	for {
		select {
		case r := <-a.scans:
			l := a.list
			if r.probed {
				a.scanning = false
			}
			// Until the user picks a row, the last computer used (or the
			// first one running Remoter) stays selected.
			keep := a.cfg.Server
			if l.picked && l.selected < len(l.devices) {
				keep = l.devices[l.selected].Addr()
			}
			pickedManual := l.picked && l.selected >= len(l.devices)
			if r.err != nil {
				l.devices, l.err = nil, r.err.Error()
			} else {
				l.devices, l.err = r.devices, ""
			}
			l.scanned = l.scanned || r.probed
			l.selected = len(l.devices)
			if !pickedManual {
				l.selectAddr(keep)
			}
			a.dirty = a.dirty || (a.client == nil && !a.manual)
		default:
			return
		}
	}
}

func (a *app) listKey(ev *sdlEvent) {
	switch ev.i32(16) {
	case scUp:
		a.list.move(-1)
		a.list.picked = true
	case scDown, scTab:
		a.list.move(1)
		a.list.picked = true
	case scEnter, scKPEnter:
		a.openSelected()
	case scF5:
		a.lastScan = time.Time{}
	default:
		return
	}
	a.dirty = true
}

// openSelected connects to the selected device, or opens the address form.
func (a *app) openSelected() {
	l := a.list
	if l.selected >= len(l.devices) {
		a.manual = true
		a.form.focus = 0
		a.formChanged()
		return
	}
	d := l.devices[l.selected]
	if d.OS == "android" && d.Remoter == "" {
		if err := openPhoneWindow(d.IP); err != nil {
			l.status, l.isErr = "Cannot open the phone: "+err.Error(), true
		} else {
			l.status, l.isErr = "Opening "+d.Name+" in its own window…", false
		}
		a.dirty = true
		return
	}
	// Hosts use the default password unless set otherwise, so computers
	// on the tailnet open without asking.
	a.form.values = [3]string{d.Addr(), "", a.cfg.PasswordFor(d.Addr(), d.Addrs()...)}
	a.connectAs(d.Name)
}

func (a *app) connect() { a.connectAs("") }

// connectAs connects to the server in the form, calling it label in the
// window title.
func (a *app) connectAs(label string) {
	f := a.form
	c, err := viewer.NewClient(f.values[0], f.values[1], f.values[2])
	if err != nil {
		f.status, f.err = err.Error(), true
		a.dirty = true
		return
	}
	a.cfg.Server, a.cfg.ID, a.cfg.Password = f.values[0], f.values[1], f.values[2]
	if a.cfg.Passwords == nil {
		a.cfg.Passwords = map[string]string{}
	}
	a.cfg.Passwords[f.values[0]] = f.values[2]
	if a.cfgPath != "" {
		if err := a.cfg.Save(a.cfgPath); err != nil {
			log.Printf("save settings: %v", err)
		}
	}
	c.Wake = a.wakeUp
	ctx, cancel := context.WithCancel(context.Background())
	if label == "" {
		label = f.values[0]
	}
	a.client, a.cancel, a.server = c, cancel, label
	a.saver, a.hostSaver, a.saverAsked, a.sessionBytes = false, false, false, 0
	a.list.status = ""
	go c.Run(ctx)
	sdl.StopTextInput()
	a.showNotice("Connecting to "+a.server+"…", time.Hour)
	a.setTitle("Remoter · connecting to " + a.server)
}

// disconnect closes the session and goes back to the connect screen with
// status shown on it.
func (a *app) disconnect(status string) {
	if a.client == nil {
		return
	}
	a.releaseHeld()
	a.closeToolbar()
	a.cancel()
	a.client, a.cancel, a.connected = nil, nil, false
	a.capture(false)
	a.stopDecoder()
	a.dropPatches()
	a.setCursor("default")
	a.mode = modeNone
	a.acks = a.acks[:0]
	a.notice = ""
	a.displays, a.sizes, a.region, a.drawing, a.dragging, a.zoomed = 0, nil, nil, false, false, false
	isErr := status != "" && status != "Disconnected."
	a.form.status, a.form.err = status, isErr
	a.list.status, a.list.isErr = status, isErr
	if strings.Contains(strings.ToLower(status), "password") {
		// This computer has its own password: ask for it.
		a.manual = true
		a.form.focus = fieldPassword
		a.form.values[fieldPassword] = ""
		a.form.status = "Enter the password for " + a.server
	}
	a.setTitle("Remoter")
	sdl.StartTextInput()
	a.dirty = true
}

// ---- session ----

func (a *app) drainClient() {
	if a.client == nil {
		return
	}
	pending := false // a decoded video picture waits to be shown
	for a.client != nil {
		var ev viewer.Event
		select {
		case ev = <-a.client.Events():
		default:
			if pending {
				a.showPicture()
			}
			return
		}
		switch ev.Kind {
		case viewer.EventConnected:
			a.connected, a.noVideo = true, ""
			a.releaseHeld()
			a.startDecoder()
			a.client.Refresh(a.dec != nil)
			if q := a.cfg.Quality; q != "" && q != "auto" {
				a.client.Send(protocol.Message{Type: protocol.TypeQuality, Text: q})
			}
			if a.saver {
				a.client.Send(protocol.Message{Type: protocol.TypeDataSaver, OK: true})
			}
			if a.cfg.RealPointer {
				a.client.Send(protocol.Message{Type: protocol.TypeRealPointer, OK: true})
			}
			a.checkMetered()
			a.capture(true)
			a.syncClipboard()
			a.setTitle("Remoter · " + a.server)
			a.showNotice("Keyboard and mouse go to the remote computer  ·  Ctrl+Alt+D releases them", 5*time.Second)
		case viewer.EventFrame:
			a.bytes += len(ev.Data)
			a.sessionBytes += int64(len(ev.Data))
			if len(ev.Data) > 0 && ev.Data[0] == 'V' {
				pending = a.videoFrame(ev.Data) || pending
			} else {
				if pending {
					a.showPicture()
					pending = false
				}
				a.tileFrame(ev.Data)
			}
		case viewer.EventMessage:
			a.hostMessage(ev.Msg)
		case viewer.EventStatus:
			a.releaseHeld()
			a.connected = false
			a.showNotice(ev.Text, time.Hour)
			a.setTitle("Remoter · " + ev.Text)
		case viewer.EventEnded:
			a.disconnect(ev.Text)
		}
	}
}

// startDecoder gives the new connection a fresh decoder, since its stream
// starts over with a key frame.
func (a *app) startDecoder() {
	a.stopDecoder()
	if a.newDec == nil {
		return
	}
	dec, err := a.newDec()
	if err != nil {
		log.Printf("H.264 off, using JPEG tiles: %v", err)
		return
	}
	a.dec, a.needKey = dec, true
}

func (a *app) stopDecoder() {
	if a.dec != nil {
		a.dec.close()
		a.dec = nil
	}
}

// videoFrame decodes an H.264 frame and reports whether it finished a
// picture. Every frame is acknowledged, shown or not.
func (a *app) videoFrame(data []byte) bool {
	v, err := stream.ParseVideo(data)
	if err != nil {
		return false
	}
	a.acks = append(a.acks, v.Seq)
	if a.dec == nil {
		return false
	}
	if v.Sharpen == nil {
		a.dropPatches()
	} else {
		a.sharpen(v)
	}
	if len(v.Frame) == 0 || a.needKey && !v.Key {
		return false
	}
	a.needKey = false
	if v.Key {
		a.followColor(v.Frame)
	}
	start := time.Now()
	got, err := a.dec.decode(v.Frame)
	a.times.addDecode(time.Since(start))
	if err != nil {
		// Usually a frame lost its reference (we joined mid-stream); a key
		// frame repairs it.
		if time.Since(a.lastIDR) > time.Second {
			a.lastIDR = time.Now()
			a.client.Refresh(true)
		}
		return false
	}
	a.frames++
	return got
}

// sharpen applies a sharpen section to the patches over the video.
func (a *app) sharpen(v *stream.Video) {
	sh, err := stream.ParseSharpen(v.Sharpen)
	if err != nil {
		log.Print(err)
		return
	}
	size := image.Pt(v.Width, v.Height)
	if sh.ClearAll || a.patchSize != size {
		a.dropPatches()
	}
	bounds := image.Rectangle{Max: size}
	if a.patchTex != 0 {
		for _, r := range sh.Clear {
			a.patchRect(r.Intersect(bounds), nil)
		}
	}
	if len(sh.Draw) == 0 {
		a.dirty = true
		return
	}
	if a.patchTex == 0 {
		a.patchTex = sdl.CreateTexture(a.ren, sdlPixelFormatABGR8888, sdlTextureStreaming, int32(size.X), int32(size.Y))
		if a.patchTex == 0 {
			log.Printf("patch texture: %s", sdl.GetError())
			return
		}
		sdl.SetTextureBlendMode(a.patchTex, sdlBlendBlend)
		sdl.SetTextureScaleMode(a.patchTex, sdlScaleLinear)
		a.patchSize = size
		// A new streaming texture holds garbage: start see-through.
		a.patchRect(bounds, nil)
	}
	imgs := make([]*image.RGBA, len(sh.Draw))
	var wg sync.WaitGroup
	for i, p := range sh.Draw {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src, err := png.Decode(bytes.NewReader(p.PNG))
			if err != nil {
				return
			}
			img, ok := src.(*image.RGBA)
			if !ok {
				img = image.NewRGBA(src.Bounds())
				draw.Draw(img, img.Rect, src, src.Bounds().Min, draw.Src)
			}
			imgs[i] = img
		}()
	}
	wg.Wait()
	for i, p := range sh.Draw {
		if img := imgs[i]; img != nil && img.Rect.Size() == p.Size() && p.In(bounds) {
			a.patchRect(p.Rectangle, img)
		}
	}
	a.dirty = true
}

// patchRect writes img into r of the patch texture, or makes r
// see-through when img is nil.
func (a *app) patchRect(r image.Rectangle, img *image.RGBA) {
	if r.Empty() {
		return
	}
	if img == nil {
		img = &image.RGBA{Pix: make([]byte, r.Dx()*r.Dy()*4), Stride: r.Dx() * 4, Rect: image.Rectangle{Max: r.Size()}}
	}
	rect := sdlRect{int32(r.Min.X), int32(r.Min.Y), int32(r.Dx()), int32(r.Dy())}
	sdl.UpdateTexture(a.patchTex, &rect, unsafe.Pointer(&img.Pix[0]), int32(img.Stride))
}

// dropPatches leaves the plain video showing.
func (a *app) dropPatches() {
	if a.patchTex != 0 {
		sdl.DestroyTexture(a.patchTex)
		a.patchTex, a.patchSize = 0, image.Point{}
		a.dirty = true
	}
}

func (a *app) showPicture() {
	p, err := a.dec.picture()
	if err != nil {
		log.Print(err)
		return
	}
	if a.videoTex == 0 || a.videoSize != image.Pt(p.w, p.h) {
		if a.videoTex != 0 {
			sdl.DestroyTexture(a.videoTex)
		}
		a.videoTex = sdl.CreateTexture(a.ren, sdlPixelFormatIYUV, sdlTextureStreaming, int32(p.w), int32(p.h))
		if a.videoTex == 0 {
			log.Printf("video texture: %s", sdl.GetError())
			return
		}
		sdl.SetTextureScaleMode(a.videoTex, sdlScaleLinear)
		a.videoSize = image.Pt(p.w, p.h)
	}
	sdl.UpdateYUVTexture(a.videoTex, nil, p.planes[0], p.pitches[0], p.planes[1], p.pitches[1], p.planes[2], p.pitches[2])
	a.mode = modeVideo
	a.dirty = true
}

func (a *app) tileFrame(data []byte) {
	u, err := stream.Parse(data)
	if err != nil {
		return
	}
	a.acks = append(a.acks, u.Seq)
	a.frames++
	if a.tileTex == 0 || a.tileSize != image.Pt(u.Width, u.Height) {
		if a.tileTex != 0 {
			sdl.DestroyTexture(a.tileTex)
		}
		a.tileTex = sdl.CreateTexture(a.ren, sdlPixelFormatABGR8888, sdlTextureStreaming, int32(u.Width), int32(u.Height))
		if a.tileTex == 0 {
			log.Printf("tile texture: %s", sdl.GetError())
			return
		}
		sdl.SetTextureScaleMode(a.tileTex, sdlScaleLinear)
		a.tileSize = image.Pt(u.Width, u.Height)
	}
	imgs := make([]*image.RGBA, len(u.Rects))
	var wg sync.WaitGroup
	for i, r := range u.Rects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src, err := jpeg.Decode(bytes.NewReader(r.JPEG))
			if err != nil {
				return
			}
			img := image.NewRGBA(src.Bounds())
			draw.Draw(img, img.Rect, src, src.Bounds().Min, draw.Src)
			imgs[i] = img
		}()
	}
	wg.Wait()
	for i, r := range u.Rects {
		img := imgs[i]
		if img == nil {
			continue
		}
		rect := sdlRect{int32(r.Min.X), int32(r.Min.Y), int32(img.Rect.Dx()), int32(img.Rect.Dy())}
		sdl.UpdateTexture(a.tileTex, &rect, unsafe.Pointer(&img.Pix[0]), int32(img.Stride))
	}
	a.mode = modeTiles
	a.dirty = true
}

func (a *app) hostMessage(m protocol.Message) {
	switch m.Type {
	case protocol.TypeCursor:
		a.setCursor(m.Cursor)
	case protocol.TypeDisplays:
		a.displays, a.display, a.allShown = m.Count, m.Display, m.All
		a.sizes, a.region = m.Sizes, m.Region.Clean()
		a.dirty = true
	case protocol.TypeDiagnostics:
		if !a.diagAsked.IsZero() { // otherwise another viewer asked
			text := m.Text
			a.diagHost = &text
		}
	case protocol.TypeQuality:
		a.quality, a.qualityScale = m.Text, m.Scale
	case protocol.TypeDataSaver:
		a.hostSaver = m.OK
	case protocol.TypeVideo:
		a.noVideo = m.Text
	case protocol.TypeClipboard:
		if m.Text != "" && m.Text != a.clip {
			a.clip = m.Text
			sdl.SetClipboardText(m.Text)
		}
	}
}

// syncClipboard sends the local clipboard to the host if it changed.
func (a *app) syncClipboard() {
	if !a.connected {
		return
	}
	if text := clipboardText(); text != "" && text != a.clip {
		a.clip = text
		a.client.Send(protocol.Message{Type: protocol.TypeClipboard, Text: text})
	}
}

func (a *app) setCursor(name string) {
	if name == "none" {
		sdl.ShowCursor(0)
		return
	}
	sdl.ShowCursor(1)
	c, ok := a.cursors[name]
	if !ok {
		id, known := systemCursors[name]
		if !known {
			id = 0
		}
		c = sdl.CreateSystemCursor(id)
		a.cursors[name] = c
	}
	if c != 0 {
		sdl.SetCursor(c)
	}
}

// capture hands all keys to the remote computer, including the desktop's own
// shortcuts (through the Wayland keyboard-shortcuts-inhibit protocol, or an
// X11 keyboard grab), and keeps the pointer inside the window.
func (a *app) capture(on bool) {
	v := int32(0)
	if on {
		v = 1
	}
	sdl.SetWindowKeyboardGrab(a.win, v)
	sdl.SetWindowMouseGrab(a.win, v)
	a.captured = on
}

func (a *app) sessionKey(ev *sdlEvent, down bool) {
	sc, sym, mod := ev.i32(16), ev.i32(20), ev.u16(24)
	if !down && a.swallow[sc] {
		delete(a.swallow, sc)
		return
	}
	if a.drawing {
		if down && sc == scEscape {
			a.cancelDrawing()
		}
		return
	}
	// Viewer shortcuts: Ctrl+Alt plus a key the remote rarely needs.
	if down && mod&kmodCtrl != 0 && mod&kmodAlt != 0 && a.shortcut(sc) {
		a.swallow[sc] = true
		return
	}
	if !a.connected {
		return
	}
	code := viewer.CodeForScancode(int(sc))
	if code == "" {
		return
	}
	if !down {
		if key, ok := a.held[code]; ok {
			delete(a.held, code)
			a.client.Input(protocol.Input{Kind: "keyup", Key: key, Code: code})
		}
		return
	}
	if code == "KeyV" && mod&kmodCtrl != 0 {
		// Make sure the remote paste uses what was copied here.
		a.syncClipboard()
	}
	key := ""
	if sym >= 0x20 && sym < 0x40000000 && sym != 0x7f {
		key = string(rune(sym))
	}
	a.held[code] = key
	a.client.Input(protocol.Input{Kind: "keydown", Key: key, Code: code})
}

// shortcut runs a viewer shortcut and reports whether sc is one.
func (a *app) shortcut(sc int32) bool {
	switch sc {
	case scD:
		// Ctrl and Alt are down on the remote now; let go of them there.
		a.releaseHeld()
		if a.captured {
			a.capture(false)
			a.showNotice("Released  ·  click the screen to give the remote computer keyboard and mouse again", 6*time.Second)
		} else {
			a.capture(true)
			a.showNotice("Keyboard and mouse go to the remote computer  ·  Ctrl+Alt+D releases them", 3*time.Second)
		}
	case scEnter:
		a.releaseHeld()
		if a.fullscreen() {
			sdl.SetWindowFullscreen(a.win, 0)
		} else {
			sdl.SetWindowFullscreen(a.win, sdlWindowFullscreenDesktop)
		}
	case scI:
		if a.connected && a.diagAsked.IsZero() {
			a.diagAsked, a.diagHost, a.linkResult = time.Now(), nil, ""
			a.linkTest = make(chan string, 1)
			go func(ch chan<- string, base string) { ch <- linkTest(base) }(a.linkTest, viewer.HTTPBase(a.client.URL))
			a.client.Send(protocol.Message{Type: protocol.TypeDiagnostics})
			a.showNotice("Collecting diagnostics and testing the connection…", 15*time.Second)
		}
	case scM:
		if a.bar.open {
			a.closeToolbar()
		} else if a.connected {
			a.openToolbar(true)
		}
	case scQ:
		if !a.connected {
			return true
		}
		cur := a.cfg.Quality
		if cur == "" {
			cur = "auto"
		}
		a.setQuality(qualities[(slices.Index(qualities, cur)+1)%len(qualities)])
	case scPageDown, scPageUp:
		if !a.connected {
			return true
		}
		step := 1
		if sc == scPageUp {
			step = -1
		}
		a.stepView(step)
	case scZ:
		if a.connected {
			a.setZoom(!a.cfg.Zoom)
		}
	default:
		return false
	}
	return true
}

// monitorLabel names a view for the toolbar and notices.
func (a *app) monitorLabel(d int) string {
	if d >= a.displays {
		return "All monitors"
	}
	return fmt.Sprintf("Monitor %d of %d", d+1, a.displays)
}

func (a *app) mouseButton(sdlButton int, down bool) {
	if a.client == nil {
		if down && sdlButton == 1 {
			a.formClick(int(a.mouse[0]), int(a.mouse[1]))
		}
		return
	}
	if !a.connected {
		return
	}
	if down && !a.captured {
		a.capture(true)
		a.showNotice("Keyboard and mouse go to the remote computer  ·  Ctrl+Alt+D releases them", 3*time.Second)
	}
	// SDL numbers buttons 1 left, 2 middle, 3 right; the host uses the
	// browser's 0, 1, 2.
	button := sdlButton - 1
	if button < 0 || button > 2 {
		return
	}
	if !down && !a.buttons[button] {
		return
	}
	a.flushMove()
	x, y := a.remotePoint()
	kind := "mouseup"
	if down {
		kind = "mousedown"
	}
	a.buttons[button] = down
	a.client.Input(protocol.Input{Kind: kind, Button: button, X: x, Y: y})
}

// remoteHolds reports whether an SDL mouse button is held down on the
// remote computer.
func (a *app) remoteHolds(sdlButton int) bool {
	b := sdlButton - 1
	return a.connected && b >= 0 && b <= 2 && a.buttons[b]
}

// flushMove sends the latest pointer position, once per pass of the event
// loop however many motion events arrived.
func (a *app) flushMove() {
	if !a.moved || !a.connected {
		a.moved = false
		return
	}
	a.moved = false
	x, y := a.remotePoint()
	a.client.Input(protocol.Input{Kind: "mousemove", X: x, Y: y})
}

func (a *app) remotePoint() (float64, float64) {
	x, y := viewer.Normalize(a.dst, a.mouse[0]*a.scale, a.mouse[1]*a.scale)
	if a.zoomed && a.picSize.X > 0 && a.picSize.Y > 0 {
		z := a.zoomSrc
		x = (z[0] + x*(z[2]-z[0])) / float64(a.picSize.X)
		y = (z[1] + y*(z[3]-z[1])) / float64(a.picSize.Y)
	}
	return x, y
}

// releaseHeld lets go of every key and button still down on the remote,
// for when their release will not reach us (focus moved away).
func (a *app) releaseHeld() {
	if a.client == nil || !a.connected {
		clear(a.held)
		clear(a.buttons)
		return
	}
	for code, key := range a.held {
		a.client.Input(protocol.Input{Kind: "keyup", Key: key, Code: code})
	}
	clear(a.held)
	x, y := a.remotePoint()
	for b, down := range a.buttons {
		if down {
			a.client.Input(protocol.Input{Kind: "mouseup", Button: b, X: x, Y: y})
		}
	}
	clear(a.buttons)
}

// ---- drawing ----

func (a *app) showNotice(text string, d time.Duration) {
	if text != a.notice && a.noticeTex != 0 {
		sdl.DestroyTexture(a.noticeTex)
		a.noticeTex = 0
	}
	a.notice, a.noticeUntil = text, time.Now().Add(d)
	a.dirty = true
}

func (a *app) setTitle(t string) {
	if t != a.title {
		a.title = t
		sdl.SetWindowTitle(a.win, t)
	}
}

// tick does the once-a-second work: frame rate in the title, notice expiry.
func (a *app) tick() {
	now := time.Now()
	if a.client != nil && a.update.Load() && !a.updateShown {
		a.updateShown = true
		a.showNotice("A new version is installed; it starts when you disconnect", 6*time.Second)
	}
	if a.client == nil && !a.manual && now.Sub(a.lastScan) > 10*time.Second {
		a.scan()
	}
	if !a.diagAsked.IsZero() {
		a.finishDiagnostics(now)
	}
	if a.connected && now.Sub(a.meteredAt) > 30*time.Second {
		a.checkMetered()
	}
	if !a.bar.open && !a.bar.tabSince.IsZero() && now.Sub(a.bar.tabSince) > 250*time.Millisecond {
		a.openToolbar(false)
	}
	if a.notice != "" && now.After(a.noticeUntil) {
		a.showNotice("", 0)
	}
	if now.Sub(a.statsAt) < time.Second {
		return
	}
	if a.connected {
		codec := "H.264"
		if a.mode == modeTiles {
			codec = "JPEG"
			switch {
			case a.noVideo != "":
				codec += " (" + a.noVideo + ")"
			case a.dec == nil:
				codec += " (no H.264 decoder here)"
			}
		}
		secs := now.Sub(a.statsAt).Seconds()
		quality := ""
		if a.quality != "" {
			quality = " · " + qualityText(a.quality, a.qualityScale)
		}
		if a.hostSaver {
			quality += " · data saver"
		}
		quality += " · " + dataText(a.sessionBytes) + " used"
		a.setTitle(fmt.Sprintf("Remoter · %s · %.0f fps · %.1f Mbit/s · %s%s", a.server,
			float64(a.frames)/secs, float64(a.bytes)*8/1e6/secs, codec, quality))
		t := a.times
		a.history = append(a.history, statSecond{
			at: now, frames: a.frames, bytes: a.bytes, codec: codec,
			decodes: t.decodes, decode: t.decode, decMax: t.decMax,
			renders: t.renders, render: t.render, rendMax: t.rendMax,
		})
		if len(a.history) > 60 {
			a.history = a.history[len(a.history)-60:]
		}
	}
	a.frames, a.bytes, a.statsAt, a.times = 0, 0, now, timings{}
}

func (a *app) render() {
	start := time.Now()
	defer func() { a.times.addRender(time.Since(start)) }()
	a.dirty = false
	var ow, oh, ww, wh int32
	sdl.GetRendererOutputSize(a.ren, &ow, &oh)
	a.out = image.Pt(int(ow), int(oh))
	sdl.GetWindowSize(a.win, &ww, &wh)
	out := image.Pt(int(ow), int(oh))
	if ww > 0 {
		a.scale = float64(ow) / float64(ww)
	}
	sdl.SetRenderDrawColor(a.ren, 0, 0, 0, 0xff)
	sdl.RenderClear(a.ren)

	if a.client == nil {
		a.drawStart(out)
	} else {
		tex, size := uintptr(0), image.Point{}
		switch a.mode {
		case modeVideo:
			tex, size = a.videoTex, a.videoSize
		case modeTiles:
			tex, size = a.tileTex, a.tileSize
		}
		if tex != 0 {
			src := a.placePicture(size, out)
			d := sdlRect{int32(a.dst.Min.X), int32(a.dst.Min.Y), int32(a.dst.Dx()), int32(a.dst.Dy())}
			sdl.RenderCopy(a.ren, tex, src, &d)
			if a.mode == modeVideo && a.patchTex != 0 && a.patchSize == size {
				sdl.RenderCopy(a.ren, a.patchTex, src, &d)
			}
			a.drawSelection()
		}
		a.drawToolbar(out)
	}

	if a.notice != "" {
		if a.noticeTex == 0 {
			img := noticeImage(a.notice, a.scale)
			a.noticeTex, a.noticeSize = a.texture(img), img.Rect.Size()
		}
		if a.noticeTex != 0 {
			d := sdlRect{int32((out.X - a.noticeSize.X) / 2), int32(16 * a.scale), int32(a.noticeSize.X), int32(a.noticeSize.Y)}
			sdl.RenderCopy(a.ren, a.noticeTex, nil, &d)
		}
	}
	sdl.RenderPresent(a.ren)
}

func (a *app) drawStart(out image.Point) {
	if a.formTex != 0 {
		sdl.DestroyTexture(a.formTex)
	}
	a.list.version = versionLine()
	img := a.list.draw(out, a.scale)
	if a.manual {
		img = a.form.draw(out, a.scale)
	}
	a.formTex = a.texture(img)
	d := sdlRect{0, 0, int32(out.X), int32(out.Y)}
	sdl.RenderCopy(a.ren, a.formTex, nil, &d)
}

// texture uploads img as a new texture.
func (a *app) texture(img *image.RGBA) uintptr {
	r := img.Rect
	if r.Empty() {
		return 0
	}
	tex := sdl.CreateTexture(a.ren, sdlPixelFormatABGR8888, sdlTextureStatic, int32(r.Dx()), int32(r.Dy()))
	if tex == 0 {
		return 0
	}
	sdl.SetTextureBlendMode(tex, sdlBlendBlend)
	sdl.UpdateTexture(tex, nil, unsafe.Pointer(&img.Pix[0]), int32(img.Stride))
	return tex
}

func (a *app) fullscreen() bool {
	return sdl.GetWindowFlags(a.win)&sdlWindowFullscreenDesktop == sdlWindowFullscreenDesktop
}

// setQuality asks the host for a picture setting and remembers it.
func (a *app) setQuality(q string) {
	if !a.connected {
		return
	}
	a.cfg.Quality = q
	if a.cfgPath != "" {
		if err := a.cfg.Save(a.cfgPath); err != nil {
			log.Printf("saving settings: %v", err)
		}
	}
	a.client.Send(protocol.Message{Type: protocol.TypeQuality, Text: q})
	a.showNotice("Picture: "+qualityLabel(q)+"  ·  Ctrl+Alt+Q changes it", 3*time.Second)
}

// setRealPointer asks the host to draw its real pointer into the picture,
// or stop, and remembers the choice.
func (a *app) setRealPointer(on bool) {
	a.cfg.RealPointer = on
	if a.cfgPath != "" {
		if err := a.cfg.Save(a.cfgPath); err != nil {
			log.Printf("saving settings: %v", err)
		}
	}
	a.client.Send(protocol.Message{Type: protocol.TypeRealPointer, OK: on})
	if on {
		a.showNotice("The computer's real pointer is drawn into the picture", 3*time.Second)
	} else {
		a.showNotice("Real pointer hidden", 2*time.Second)
	}
}

// setSaver turns data saver on or off for this session.
func (a *app) setSaver(on bool) {
	if !a.connected {
		return
	}
	a.saver = on
	a.client.Send(protocol.Message{Type: protocol.TypeDataSaver, OK: on})
	if on {
		a.showNotice("Data saver on: at most 15 fps, half resolution  ·  "+dataText(a.sessionBytes)+" used so far", 4*time.Second)
	} else if a.cfg.SaverOnMetered {
		// Undoes "Always on metered": the next metered connection asks.
		a.cfg.SaverOnMetered = false
		if a.cfgPath != "" {
			if err := a.cfg.Save(a.cfgPath); err != nil {
				log.Printf("saving settings: %v", err)
			}
		}
		a.showNotice("Data saver off  ·  it will ask again on the next metered connection", 4*time.Second)
	} else {
		a.showNotice("Data saver off", 2*time.Second)
	}
}

// checkMetered looks at whether the connection is metered, in the
// background, and offers data saver the first time it is.
func (a *app) checkMetered() {
	a.meteredAt = time.Now()
	if a.saver || a.saverAsked {
		return
	}
	go func() {
		m, err := metered()
		if err != nil || !m {
			return
		}
		a.later(func() {
			if !a.connected || a.saver || a.saverAsked {
				return
			}
			a.saverAsked = true
			if a.cfg.SaverOnMetered {
				a.setSaver(true)
				a.showNotice("Metered connection: data saver is on  ·  the toolbar turns it off", 5*time.Second)
				return
			}
			a.showNotice("", 0)
			a.openToolbar(true)
			a.bar.ask = true
		})
	}()
}

// dataText is a byte count for people: "820 KB", "12.3 MB", "1.04 GB".
func dataText(n int64) string {
	switch {
	case n < 1e6:
		return fmt.Sprintf("%.0f KB", float64(n)/1e3)
	case n < 1e9:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%.2f GB", float64(n)/1e9)
}

// followColor converts the picture the way the stream's SPS says it was
// encoded: OpenH264 hosts send BT.601, GPU encoders BT.709. A stream that
// does not say gets what browsers do, BT.601 for SD and BT.709 for HD.
func (a *app) followColor(frame []byte) {
	c, ok := h264.StreamColor(frame)
	if !ok {
		return
	}
	mode, info := int32(sdlYUVAutomatic), "unspecified (BT.601 for SD, BT.709 for HD)"
	if c.Described {
		switch c.Matrix {
		case 1:
			mode, info = sdlYUVBT709, "BT.709"
		case 5, 6:
			mode, info = sdlYUVBT601, "BT.601"
			if c.FullRange {
				mode, info = sdlYUVJPEG, "BT.601 full range"
			}
		default:
			info = fmt.Sprintf("matrix %d (shown as automatic)", c.Matrix)
		}
	}
	if c.FullRange && mode != sdlYUVJPEG {
		info += ", full range (shown as limited)"
	}
	a.colorInfo = info
	if mode == a.yuvMode {
		return
	}
	a.yuvMode = mode
	sdl.SetYUVConversionMode(mode)
	// Renderers pick the conversion when a texture is made.
	if a.videoTex != 0 {
		sdl.DestroyTexture(a.videoTex)
		a.videoTex, a.videoSize = 0, image.Point{}
	}
}

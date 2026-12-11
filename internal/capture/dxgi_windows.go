//go:build windows

package capture

import (
	"errors"
	"fmt"
	"image"
	"log"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/kbinani/screenshot"
)

// windowsSource captures with DXGI Desktop Duplication, which copies the
// composed desktop on the GPU and only when it changed, and falls back to
// GDI where duplication is not available (remote desktop sessions, some
// virtual machines) or while it is being re-created.
type windowsSource struct {
	display int
	dxgi    *dxgi
	gdi     *gdi
	retry   time.Time
	logged  string
}

const (
	// dxgiWait is how long a capture waits for the desktop to change.
	dxgiWait      = 50 * time.Millisecond
	dxgiRetry     = 3 * time.Second
	dxgiLostRetry = 200 * time.Millisecond
)

// dxgiAllowed is set once SelfTestDXGI has passed in a child process, so a
// driver that crashes on desktop duplication cannot take the host down.
var dxgiAllowed atomic.Bool

// EnableDXGI lets captures use desktop duplication.
func EnableDXGI() { dxgiAllowed.Store(true) }

// SelfTestDXGI duplicates the first display and takes a few frames. Run it
// in a child process before calling EnableDXGI.
func SelfTestDXGI() error {
	d, err := newDXGI(0)
	if err != nil {
		return err
	}
	defer d.Close()
	for range 3 {
		img, err := d.Capture()
		if err != nil && !errors.Is(err, errNoFrame) {
			return err
		}
		if err == nil && img.Bounds() != d.bounds {
			return fmt.Errorf("frame is %v, want %v", img.Bounds(), d.bounds)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func (s *windowsSource) Capture() (image.Image, error) {
	img, _, err := s.CaptureWait(dxgiWait)
	return img, err
}

// CaptureWait waits up to wait for the desktop to change. fresh is false
// when it did not and img is the last picture again.
func (s *windowsSource) CaptureWait(wait time.Duration) (img image.Image, fresh bool, err error) {
	if s.dxgi == nil && dxgiAllowed.Load() && time.Now().After(s.retry) {
		d, err := newDXGI(s.display)
		if err != nil {
			s.retry = time.Now().Add(dxgiRetry)
			s.note(fmt.Sprintf("screen capture: GDI (desktop duplication unavailable: %v)", err))
		} else {
			s.dxgi = d
			s.note(fmt.Sprintf("screen capture: DXGI desktop duplication, %dx%d, %s", d.bounds.Dx(), d.bounds.Dy(), d.mode))
		}
	}
	if s.dxgi != nil {
		img, fresh, err := s.dxgi.capture(wait)
		if err == nil {
			return img, fresh, nil
		}
		if errors.Is(err, errNoFrame) {
			img, err := s.gdi.Capture()
			return img, true, err
		}
		// Usually a mode change or the secure desktop: start over soon.
		s.dxgi.Close()
		s.dxgi = nil
		s.retry = time.Now().Add(dxgiLostRetry)
		if !errors.Is(err, errAccessLost) {
			s.retry = time.Now().Add(dxgiRetry)
			s.note(fmt.Sprintf("screen capture: GDI (desktop duplication failed: %v)", err))
		}
	}
	img, err = s.gdi.Capture()
	return img, true, err
}

// note logs a change of capture method once.
func (s *windowsSource) note(msg string) {
	if msg != s.logged {
		s.logged = msg
		log.Print(msg)
	}
}

func (s *windowsSource) Close() {
	if s.dxgi != nil {
		s.dxgi.Close()
		s.dxgi = nil
	}
	s.gdi.Close()
}

var (
	dxgiDLL               = syscall.NewLazyDLL("dxgi.dll")
	d3d11DLL              = syscall.NewLazyDLL("d3d11.dll")
	procCreateDXGIFactory = dxgiDLL.NewProc("CreateDXGIFactory1")
	procD3D11CreateDevice = d3d11DLL.NewProc("D3D11CreateDevice")

	iidIDXGIFactory1  = guid{0x770aae78, 0xf26f, 0x4dba, [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	iidIDXGIOutput1   = guid{0x00cddea8, 0x939b, 0x4b83, [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidIDXGIOutput5   = guid{0x80a07424, 0xab52, 0x42eb, [8]byte{0x83, 0x3c, 0x0c, 0x42, 0xfd, 0x28, 0x2d, 0x98}}
	iidID3D11Texture2 = guid{0x6f15aaf2, 0xd208, 0x4e89, [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}

	errAccessLost = errors.New("desktop duplication access lost")
	errNoFrame    = errors.New("desktop duplication: no frame yet")
)

type guid struct {
	a    uint32
	b, c uint16
	d    [8]byte
}

// COM vtable slots used here.
const (
	vQueryInterface = 0
	vRelease        = 2

	vFactoryEnumAdapters = 7  // IDXGIFactory
	vAdapterEnumOutputs  = 7  // IDXGIAdapter
	vOutputGetDesc       = 7  // IDXGIOutput
	vOutputDuplicate     = 22 // IDXGIOutput1::DuplicateOutput
	vOutputDuplicate1    = 26 // IDXGIOutput5::DuplicateOutput1

	vDupGetDesc          = 7  // IDXGIOutputDuplication
	vDupAcquireNextFrame = 8  //
	vDupReleaseFrame     = 14 //

	vDeviceCreateTexture2D = 5  // ID3D11Device
	vContextMap            = 14 // ID3D11DeviceContext
	vContextUnmap          = 15 //
	vContextCopyResource   = 47 //

	hrWaitTimeout = 0x887A0027 // DXGI_ERROR_WAIT_TIMEOUT
	hrAccessLost  = 0x887A0026 // DXGI_ERROR_ACCESS_LOST
	hrNotFound    = 0x887A0002 // DXGI_ERROR_NOT_FOUND

	driverTypeUnknown  = 0
	sdkVersion         = 7
	formatB8G8R8A8     = 87
	formatRGBA16Float  = 10 // DXGI_FORMAT_R16G16B16A16_FLOAT: scRGB, what HDR desktops are
	duplDescSize       = 36 // DXGI_OUTDUPL_DESC
	usageStaging       = 3
	cpuAccessRead      = 0x20000
	mapRead            = 1
	rotationIdentity   = 1
	outputDescSize     = 96
	frameInfoSize      = 48
	texture2DDescSize  = 44
	mappedResourceSize = 16
)

// comCall calls method slot of the COM object obj and returns its HRESULT.
// Pointers that callers convert to uintptr in args (out-parameters on
// their stack) must stay put while Windows writes through them;
// go:uintptrescapes moves them to the heap and keeps them alive for the
// call, which a plain ...uintptr helper does not.
//
//go:uintptrescapes
func comCall(obj unsafe.Pointer, slot int, args ...uintptr) uint32 {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, slot*int(unsafe.Sizeof(uintptr(0)))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	return uint32(r)
}

func release(obj *unsafe.Pointer) {
	if *obj != nil {
		comCall(*obj, vRelease)
		*obj = nil
	}
}

type dxgi struct {
	bounds  image.Rectangle
	format  uint32      // of the frames: formatB8G8R8A8 or formatRGBA16Float
	gdiName [32]uint16  // the output's GDI device name, to look up its SDR white
	sdr     float64     // SDR white as a multiple of 80 nits, for HDR frames
	sdrAt   time.Time   // when sdr was looked up
	table   *scRGBTable // HDR frames to SDR colours at sdr
	mode    string      // how frames come, for the log

	device  unsafe.Pointer // ID3D11Device
	context unsafe.Pointer // ID3D11DeviceContext
	dup     unsafe.Pointer // IDXGIOutputDuplication
	staging unsafe.Pointer // ID3D11Texture2D the CPU can read
	imgs    [2]*image.RGBA // returned in turn, see Source
	turn    int
	have    bool
}

// newDXGI starts duplicating the output that shows display.
func newDXGI(display int) (d *dxgi, err error) {
	if err := procCreateDXGIFactory.Find(); err != nil {
		return nil, err
	}
	if err := procD3D11CreateDevice.Find(); err != nil {
		return nil, err
	}
	dpiAware()
	if screenshot.NumActiveDisplays() <= display {
		return nil, errors.New("display not found")
	}
	want := screenshot.GetDisplayBounds(display)

	var factory unsafe.Pointer
	if r, _, _ := procCreateDXGIFactory.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&factory))); r != 0 {
		return nil, fmt.Errorf("CreateDXGIFactory1: %#x", uint32(r))
	}
	defer release(&factory)

	// Find the adapter and output whose desktop area is the display.
	var adapter, output unsafe.Pointer
	var device [32]uint16
	for i := 0; ; i++ {
		var a unsafe.Pointer
		if hr := comCall(factory, vFactoryEnumAdapters, uintptr(i), uintptr(unsafe.Pointer(&a))); hr != 0 {
			break
		}
		for j := 0; ; j++ {
			var o unsafe.Pointer
			if hr := comCall(a, vAdapterEnumOutputs, uintptr(j), uintptr(unsafe.Pointer(&o))); hr != 0 {
				break
			}
			var desc [outputDescSize]byte
			if comCall(o, vOutputGetDesc, uintptr(unsafe.Pointer(&desc[0]))) == 0 {
				rc := (*[4]int32)(unsafe.Pointer(&desc[64]))
				r := image.Rect(int(rc[0]), int(rc[1]), int(rc[2]), int(rc[3]))
				rotation := *(*uint32)(unsafe.Pointer(&desc[84]))
				if r == want && rotation <= rotationIdentity {
					adapter, output = a, o
					device = *(*[32]uint16)(unsafe.Pointer(&desc[0]))
					break
				}
			}
			release(&o)
		}
		if output != nil {
			break
		}
		release(&a)
	}
	if output == nil {
		return nil, fmt.Errorf("no unrotated output at %v", want)
	}
	defer release(&adapter)
	defer release(&output)

	d = &dxgi{bounds: want, gdiName: device}
	defer func() {
		if err != nil {
			d.Close()
		}
	}()
	if r, _, _ := procD3D11CreateDevice.Call(uintptr(adapter), driverTypeUnknown, 0, 0, 0, 0, sdkVersion,
		uintptr(unsafe.Pointer(&d.device)), 0, uintptr(unsafe.Pointer(&d.context))); r != 0 {
		return nil, fmt.Errorf("D3D11CreateDevice: %#x", uint32(r))
	}
	// With HDR on, the old DuplicateOutput hands out the desktop squeezed
	// into 8 bits without regard for the SDR brightness, which looks far
	// too dark or washed out. DuplicateOutput1 can hand out the scRGB the
	// desktop is composed in, which capture turns into SDR colours itself.
	// It returns 8-bit frames as before while HDR is off.
	d.format = formatB8G8R8A8
	d.mode = "8-bit"
	var output5 unsafe.Pointer
	if comCall(output, vQueryInterface, uintptr(unsafe.Pointer(&iidIDXGIOutput5)), uintptr(unsafe.Pointer(&output5))) == 0 {
		formats := [2]uint32{formatRGBA16Float, formatB8G8R8A8}
		hr := comCall(output5, vOutputDuplicate1, uintptr(d.device), 0, uintptr(len(formats)), uintptr(unsafe.Pointer(&formats[0])), uintptr(unsafe.Pointer(&d.dup)))
		release(&output5)
		if hr != 0 {
			d.dup = nil
			d.mode = fmt.Sprintf("8-bit (DuplicateOutput1: %#x)", hr)
		}
	}
	if d.dup != nil {
		var dd [duplDescSize]byte
		comCall(d.dup, vDupGetDesc, uintptr(unsafe.Pointer(&dd[0])))
		switch f := *(*uint32)(unsafe.Pointer(&dd[16])); f { // ModeDesc.Format
		case formatB8G8R8A8:
		case formatRGBA16Float:
			d.format = formatRGBA16Float
			d.mode = "HDR"
		default:
			release(&d.dup)
			d.mode = fmt.Sprintf("8-bit (DuplicateOutput1 gave format %d)", f)
		}
	}
	if d.dup == nil {
		var output1 unsafe.Pointer
		if hr := comCall(output, vQueryInterface, uintptr(unsafe.Pointer(&iidIDXGIOutput1)), uintptr(unsafe.Pointer(&output1))); hr != 0 {
			return nil, fmt.Errorf("IDXGIOutput1: %#x", hr)
		}
		defer release(&output1)
		if hr := comCall(output1, vOutputDuplicate, uintptr(d.device), uintptr(unsafe.Pointer(&d.dup))); hr != 0 {
			return nil, fmt.Errorf("DuplicateOutput: %#x", hr)
		}
	}
	if d.format == formatRGBA16Float {
		d.updateSDR()
		d.mode = fmt.Sprintf("HDR, shown at its SDR white of %.0f nits", d.sdr*80)
	}

	w, h := want.Dx(), want.Dy()
	var desc [texture2DDescSize]byte
	le := (*[11]uint32)(unsafe.Pointer(&desc[0]))
	*le = [11]uint32{uint32(w), uint32(h), 1, 1, d.format, 1, 0, usageStaging, 0, cpuAccessRead, 0}
	if hr := comCall(d.device, vDeviceCreateTexture2D, uintptr(unsafe.Pointer(&desc[0])), 0, uintptr(unsafe.Pointer(&d.staging))); hr != 0 {
		return nil, fmt.Errorf("CreateTexture2D: %#x", hr)
	}
	d.imgs = [2]*image.RGBA{image.NewRGBA(want), image.NewRGBA(want)}
	return d, nil
}

// Capture returns the desktop as of now. When nothing changed since the
// last call, it waits up to 50 ms and then returns the same image again.
func (d *dxgi) Capture() (image.Image, error) {
	img, _, err := d.capture(dxgiWait)
	return img, err
}

// capture waits up to wait for the next frame; fresh is false when none
// came and img is the last picture again.
func (d *dxgi) capture(wait time.Duration) (img image.Image, fresh bool, err error) {
	var info [frameInfoSize]byte
	var res unsafe.Pointer // IDXGIResource
	// Wait for the next frame, so an uncapped stream runs at the
	// display's rate instead of copying the same picture again and again.
	timeout := uintptr(wait / time.Millisecond)
	if !d.have {
		timeout = 500 // the first frame can take a moment
	}
	switch hr := comCall(d.dup, vDupAcquireNextFrame, timeout, uintptr(unsafe.Pointer(&info[0])), uintptr(unsafe.Pointer(&res))); hr {
	case 0:
	case hrWaitTimeout:
		if d.have {
			return d.imgs[d.turn], false, nil
		}
		return nil, false, errNoFrame
	case hrAccessLost:
		return nil, false, errAccessLost
	default:
		return nil, false, fmt.Errorf("AcquireNextFrame: %#x", hr)
	}
	defer comCall(d.dup, vDupReleaseFrame)
	defer release(&res)

	lastPresent := *(*int64)(unsafe.Pointer(&info[0]))
	if lastPresent == 0 && d.have {
		// Only the pointer moved; the picture is the same.
		return d.imgs[d.turn], false, nil
	}
	var tex unsafe.Pointer
	if hr := comCall(res, vQueryInterface, uintptr(unsafe.Pointer(&iidID3D11Texture2)), uintptr(unsafe.Pointer(&tex))); hr != 0 {
		return nil, false, fmt.Errorf("frame texture: %#x", hr)
	}
	comCall(d.context, vContextCopyResource, uintptr(d.staging), uintptr(tex))
	release(&tex)

	var mapped [mappedResourceSize]byte
	if hr := comCall(d.context, vContextMap, uintptr(d.staging), 0, mapRead, 0, uintptr(unsafe.Pointer(&mapped[0]))); hr != 0 {
		return nil, false, fmt.Errorf("Map: %#x", hr)
	}
	defer comCall(d.context, vContextUnmap, uintptr(d.staging), 0)
	data := *(*unsafe.Pointer)(unsafe.Pointer(&mapped[0]))
	pitch := int(*(*uint32)(unsafe.Pointer(&mapped[8])))

	w, h := d.bounds.Dx(), d.bounds.Dy()
	if d.format == formatRGBA16Float {
		if pitch < w*8 || data == nil {
			return nil, false, errors.New("Map: bad row pitch")
		}
		if time.Since(d.sdrAt) > sdrRecheck {
			d.updateSDR()
		}
		d.turn ^= 1
		rgba := d.imgs[d.turn]
		table := d.table
		parallelRows(h, func(y0, y1 int) {
			for y := y0; y < y1; y++ {
				table.convertRow(rgba.Pix[y*rgba.Stride:y*rgba.Stride+w*4], unsafe.Slice((*byte)(unsafe.Add(data, y*pitch)), w*8))
			}
		})
		d.have = true
		return rgba, true, nil
	}
	if pitch < w*4 || data == nil {
		return nil, false, errors.New("Map: bad row pitch")
	}
	d.turn ^= 1
	rgba := d.imgs[d.turn]
	// BGRA -> RGBA, four bytes at a time, on every core.
	parallelRows(h, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			src := unsafe.Slice((*uint32)(unsafe.Add(data, y*pitch)), w)
			dst := unsafe.Slice((*uint32)(unsafe.Pointer(&rgba.Pix[y*rgba.Stride])), w)
			for i, v := range src {
				dst[i] = 0xFF000000 | v&0x0000FF00 | (v&0xFF)<<16 | (v>>16)&0xFF
			}
		}
	})
	d.have = true
	return rgba, true, nil
}

// sdrRecheck is how often HDR capture looks up the SDR white level again,
// in case it was changed in Windows' settings.
const sdrRecheck = 2 * time.Second

// updateSDR looks up the SDR white level and rebuilds the conversion table
// when it changed. Without it, 1.0 (80 nits) is taken as white.
func (d *dxgi) updateSDR() {
	d.sdrAt = time.Now()
	scale, err := sdrWhiteScale(d.gdiName)
	if err != nil {
		if d.table == nil {
			log.Printf("screen capture: no SDR white level for HDR (%v), using 80 nits", err)
		}
		scale = 1
	}
	if d.table == nil || scale != d.sdr {
		if d.table != nil {
			log.Printf("screen capture: SDR white level now %.0f nits", scale*80)
		}
		d.sdr, d.table = scale, newSCRGBTable(scale)
	}
}

func (d *dxgi) Close() {
	release(&d.staging)
	release(&d.dup)
	release(&d.context)
	release(&d.device)
}

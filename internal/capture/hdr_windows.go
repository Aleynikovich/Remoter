//go:build windows

package capture

import (
	"encoding/binary"
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

var (
	procGetDisplayConfigBufferSizes = user32.NewProc("GetDisplayConfigBufferSizes")
	procQueryDisplayConfig          = user32.NewProc("QueryDisplayConfig")
	procDisplayConfigGetDeviceInfo  = user32.NewProc("DisplayConfigGetDeviceInfo")
)

const (
	qdcOnlyActivePaths  = 2
	pathInfoSize        = 72 // DISPLAYCONFIG_PATH_INFO
	modeInfoSize        = 64 // DISPLAYCONFIG_MODE_INFO
	infoGetSourceName   = 1  // DISPLAYCONFIG_DEVICE_INFO_GET_SOURCE_NAME
	infoGetSDRWhite     = 11 // DISPLAYCONFIG_DEVICE_INFO_GET_SDR_WHITE_LEVEL
	sourceNameSize      = 84 // DISPLAYCONFIG_SOURCE_DEVICE_NAME
	sdrWhiteLevelSize   = 24 // DISPLAYCONFIG_SDR_WHITE_LEVEL
	sdrWhiteLevelPer80n = 1000
)

// sdrWhiteScale returns how many times 80 nits SDR white is drawn at on the
// monitor whose GDI device name (\\.\DISPLAY1) is device: the "SDR content
// brightness" of Windows' HDR settings, as a multiplier of scRGB 1.0.
func sdrWhiteScale(device [32]uint16) (float64, error) {
	if err := procDisplayConfigGetDeviceInfo.Find(); err != nil {
		return 0, err
	}
	var nPaths, nModes uint32
	var paths, modes []byte
	for range 3 { // the layout can change between the two calls
		if r, _, _ := procGetDisplayConfigBufferSizes.Call(qdcOnlyActivePaths, uintptr(unsafe.Pointer(&nPaths)), uintptr(unsafe.Pointer(&nModes))); r != 0 {
			return 0, fmt.Errorf("GetDisplayConfigBufferSizes: %d", r)
		}
		if nPaths == 0 {
			return 0, errors.New("no active displays")
		}
		paths = make([]byte, int(nPaths)*pathInfoSize)
		modes = make([]byte, int(max(nModes, 1))*modeInfoSize)
		r, _, _ := procQueryDisplayConfig.Call(qdcOnlyActivePaths, uintptr(unsafe.Pointer(&nPaths)), uintptr(unsafe.Pointer(&paths[0])),
			uintptr(unsafe.Pointer(&nModes)), uintptr(unsafe.Pointer(&modes[0])), 0)
		if r == 0 {
			break
		}
		if r != 122 { // ERROR_INSUFFICIENT_BUFFER
			return 0, fmt.Errorf("QueryDisplayConfig: %d", r)
		}
		nPaths = 0
	}
	le := binary.LittleEndian
	for i := range int(nPaths) {
		p := paths[i*pathInfoSize:]
		// sourceInfo: adapterId (LUID) at 0, id at 8; targetInfo:
		// adapterId at 20, id at 28.
		var name [sourceNameSize]byte
		le.PutUint32(name[0:], infoGetSourceName)
		le.PutUint32(name[4:], sourceNameSize)
		copy(name[8:20], p[0:12])
		if r, _, _ := procDisplayConfigGetDeviceInfo.Call(uintptr(unsafe.Pointer(&name[0]))); r != 0 {
			continue
		}
		if got := (*[32]uint16)(unsafe.Pointer(&name[20])); syscall.UTF16ToString(got[:]) != syscall.UTF16ToString(device[:]) {
			continue
		}
		var white [sdrWhiteLevelSize]byte
		le.PutUint32(white[0:], infoGetSDRWhite)
		le.PutUint32(white[4:], sdrWhiteLevelSize)
		copy(white[8:20], p[20:32])
		if r, _, _ := procDisplayConfigGetDeviceInfo.Call(uintptr(unsafe.Pointer(&white[0]))); r != 0 {
			return 0, fmt.Errorf("SDR white level: %d", r)
		}
		level := le.Uint32(white[20:])
		if level == 0 {
			return 0, errors.New("SDR white level is 0")
		}
		return float64(level) / sdrWhiteLevelPer80n, nil
	}
	return 0, errors.New("display not in the display configuration")
}

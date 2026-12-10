package viewerapp

import (
	"encoding/json"
	"log"
	"math"
	"os"
	"os/exec"
)

// highDPIFlag is the window flag for sharp output on scaled displays, or 0
// where asking for it would show the picture at the wrong size.
//
// With it, SDL 2 on Wayland draws at the output's fractional scale through
// a wp_viewport, and destroys that viewport when the window reaches an
// output with a whole-number scale. Hyprland keeps shrinking the window's
// buffers by the old ratio after that, so on a laptop at 133% with a
// monitor at 100% the window filled only the top-left 75% of the monitor,
// the rest showing stale pixels, and pointer positions were off by as
// much. SDL creates the first viewport before it knows the window's output,
// so a window opened on the 100% monitor got it too. Without the flag, SDL
// uses no viewport and Hyprland scales the window itself: right everywhere,
// a little soft on the fractional display. Seen on Hyprland 0.56.2; likely
// the stale surface size in https://github.com/hyprwm/Hyprland/discussions/17010,
// so drop this once a fixed Hyprland is common.
func highDPIFlag() uint32 {
	if sdl.GetCurrentVideoDriver() != "wayland" || os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") == "" {
		return sdlWindowAllowHighDPI
	}
	out, err := exec.Command("hyprctl", "-j", "monitors").Output()
	if err != nil {
		return sdlWindowAllowHighDPI
	}
	var monitors []struct {
		Name  string  `json:"name"`
		Scale float64 `json:"scale"`
	}
	if json.Unmarshal(out, &monitors) != nil {
		return sdlWindowAllowHighDPI
	}
	scales := make([]float64, len(monitors))
	for i, m := range monitors {
		scales[i] = m.Scale
	}
	if mixesFractionalScale(scales) {
		log.Printf("display: Hyprland mixes fractional and whole scales %v; letting it scale the window", scales)
		return 0
	}
	return sdlWindowAllowHighDPI
}

// mixesFractionalScale reports whether some output has a fractional scale
// and another a whole-number one, the case where SDL would drop the
// window's viewport on the way between them.
func mixesFractionalScale(scales []float64) bool {
	var fractional, whole bool
	for _, s := range scales {
		if s <= 0 {
			continue
		}
		if math.Abs(s-math.Round(s)) < 0.01 {
			whole = true
		} else {
			fractional = true
		}
	}
	return fractional && whole
}

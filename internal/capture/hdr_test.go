package capture

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestHalfToFloat(t *testing.T) {
	for _, c := range []struct {
		h    uint16
		want float32
	}{
		{0x0000, 0},
		{0x3c00, 1},
		{0x3800, 0.5},
		{0x4000, 2},
		{0x4100, 2.5},
		{0xc000, -2},
		{0x0001, 1.0 / (1 << 24)},
		{0x7bff, 65504},
	} {
		if got := halfToFloat(c.h); got != c.want {
			t.Errorf("halfToFloat(%#04x) = %v, want %v", c.h, got, c.want)
		}
	}
	if !math.IsInf(float64(halfToFloat(0x7c00)), 1) || !math.IsNaN(float64(halfToFloat(0x7e00))) {
		t.Error("Inf or NaN decoded wrong")
	}
}

// SDR content drawn at an SDR white of 200 nits (scale 2.5) comes back as
// the sRGB values it started as.
func TestSCRGBTable(t *testing.T) {
	tab := newSCRGBTable(2.5)
	half := func(f float32) uint16 {
		// Exact for the values used here.
		b := math.Float32bits(f)
		if f == 0 {
			return 0
		}
		return uint16(b>>16&0x8000 | ((b>>23&0xff)-127+15)<<10 | b>>13&0x3ff)
	}
	for _, c := range []struct {
		linear float32 // as SDR content, 0..1
		want   uint8
	}{
		{0, 0},
		{1, 255},
		{0.5, 188},
		{0.25, 137},
		{-0.5, 0},
		{3, 255}, // a highlight above SDR white
	} {
		if got := tab[half(c.linear*2.5)]; math.Abs(float64(got)-float64(c.want)) > 1 {
			t.Errorf("linear %v at SDR white 2.5 = %d, want %d", c.linear, got, c.want)
		}
	}
	if tab[0x7e00] != 0 || tab[0x7c00] != 255 {
		t.Error("NaN must be black and +Inf white")
	}

	src := make([]byte, 16)
	le := binary.LittleEndian
	le.PutUint16(src[0:], half(2.5)) // white
	le.PutUint16(src[2:], half(2.5))
	le.PutUint16(src[4:], half(2.5))
	le.PutUint16(src[6:], 0) // alpha is ignored
	le.PutUint16(src[8:], half(2.5))
	dst := make([]byte, 8)
	tab.convertRow(dst, src)
	if want := []byte{255, 255, 255, 255, 255, 0, 0, 255}; string(dst) != string(want) {
		t.Errorf("convertRow = %v, want %v", dst, want)
	}
}

package capture

import (
	"encoding/binary"
	"math"
)

// With HDR on, Windows composes the desktop in scRGB: linear light, 16-bit
// floats, where 1.0 is 80 nits and ordinary (SDR) content is drawn at the
// "SDR content brightness", sdrScale times that. Dividing by sdrScale and
// applying the sRGB curve gives back the colours SDR content has, which is
// how the desktop looks to the person in front of it. HDR highlights
// brighter than SDR white are clipped.

// scRGBTable maps each 16-bit float to the sRGB byte of its value divided
// by sdrScale.
type scRGBTable [65536]uint8

func newSCRGBTable(sdrScale float64) *scRGBTable {
	if !(sdrScale > 0) {
		sdrScale = 1
	}
	t := new(scRGBTable)
	for i := range t {
		v := float64(halfToFloat(uint16(i))) / sdrScale
		switch {
		case !(v > 0): // also NaN
			t[i] = 0
		case v >= 1:
			t[i] = 255
		default:
			if v <= 0.0031308 {
				v *= 12.92
			} else {
				v = 1.055*math.Pow(v, 1/2.4) - 0.055
			}
			t[i] = uint8(math.Round(v * 255))
		}
	}
	return t
}

// convertRow turns one row of R16G16B16A16 floats (src, 8 bytes a pixel)
// into opaque RGBA bytes (dst, 4 bytes a pixel).
func (t *scRGBTable) convertRow(dst, src []byte) {
	le := binary.LittleEndian
	n := min(len(dst)/4, len(src)/8)
	for i := range n {
		s := src[i*8 : i*8+8 : i*8+8]
		d := dst[i*4 : i*4+4 : i*4+4]
		d[0] = t[le.Uint16(s[0:])]
		d[1] = t[le.Uint16(s[2:])]
		d[2] = t[le.Uint16(s[4:])]
		d[3] = 0xff
	}
}

// halfToFloat decodes an IEEE 754 half-precision float.
func halfToFloat(h uint16) float32 {
	sign := uint32(h>>15) << 31
	exp := uint32(h>>10) & 0x1f
	frac := uint32(h) & 0x3ff
	switch exp {
	case 0:
		// Zero or subnormal: frac × 2^-24.
		f := float32(frac) / (1 << 24)
		if sign != 0 {
			f = -f
		}
		return f
	case 0x1f:
		return math.Float32frombits(sign | 0x7f800000 | frac<<13) // Inf or NaN
	}
	return math.Float32frombits(sign | (exp+127-15)<<23 | frac<<13)
}

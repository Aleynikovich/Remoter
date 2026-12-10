// Package stream turns screen captures into compact screen updates and back.
//
// An update is one binary WebSocket message, little endian:
//
//	u8  'U'                 message kind
//	u32 seq                 increases by one per update
//	u16 width, height       full screen size in pixels
//	u16 count               number of rectangles that follow
//	count times:
//	  u16 x, y, w, h        where the rectangle goes on the screen
//	  u32 n                 length of the JPEG image
//	  n bytes               the JPEG image, exactly w×h pixels
//
// Viewers keep the last picture and draw each rectangle over it.
//
// When every viewer can decode H.264 the host sends video frames instead:
//
//	u8  'V'
//	u32 seq
//	u16 width, height       picture size in pixels
//	u8  flags               1 = key frame (starts with SPS and PPS),
//	                        2 = a sharpen section comes first
//	[u32 n, n bytes]        the sharpen section, with flag 2 (see Sharpener)
//	... the frame as H.264 Annex B, possibly empty with flag 2
//
// Only viewers that asked for sharpen sections get flag 2; a viewer drops
// its patches on a frame without one.
package stream

import (
	"encoding/binary"
	"errors"
	"image"
)

const (
	kindUpdate = 'U'
	kindVideo  = 'V'
)

// Rect is one changed area of the screen and its JPEG encoding.
type Rect struct {
	image.Rectangle
	JPEG []byte
}

// Update is a set of changed rectangles.
type Update struct {
	Seq    uint32
	Width  int
	Height int
	Rects  []Rect
}

// Full reports whether the update covers the whole screen, which is what a
// viewer that just joined needs before it can show anything.
func (u *Update) Full() bool {
	area := 0
	for _, r := range u.Rects {
		area += r.Dx() * r.Dy()
	}
	return area >= u.Width*u.Height
}

// Marshal encodes the update into buf, reusing its storage.
func (u *Update) Marshal(buf []byte) []byte {
	le := binary.LittleEndian
	buf = append(buf[:0], kindUpdate)
	buf = le.AppendUint32(buf, u.Seq)
	buf = le.AppendUint16(buf, uint16(u.Width))
	buf = le.AppendUint16(buf, uint16(u.Height))
	buf = le.AppendUint16(buf, uint16(len(u.Rects)))
	for _, r := range u.Rects {
		buf = le.AppendUint16(buf, uint16(r.Min.X))
		buf = le.AppendUint16(buf, uint16(r.Min.Y))
		buf = le.AppendUint16(buf, uint16(r.Dx()))
		buf = le.AppendUint16(buf, uint16(r.Dy()))
		buf = le.AppendUint32(buf, uint32(len(r.JPEG)))
		buf = append(buf, r.JPEG...)
	}
	return buf
}

// Parse decodes an update. The returned JPEG slices point into data.
func Parse(data []byte) (*Update, error) {
	le := binary.LittleEndian
	bad := errors.New("stream: malformed update")
	if len(data) < 11 || data[0] != kindUpdate {
		return nil, bad
	}
	u := &Update{
		Seq:    le.Uint32(data[1:]),
		Width:  int(le.Uint16(data[5:])),
		Height: int(le.Uint16(data[7:])),
	}
	n := int(le.Uint16(data[9:]))
	data = data[11:]
	for range n {
		if len(data) < 12 {
			return nil, bad
		}
		x, y := int(le.Uint16(data)), int(le.Uint16(data[2:]))
		w, h := int(le.Uint16(data[4:])), int(le.Uint16(data[6:]))
		size := int(le.Uint32(data[8:]))
		data = data[12:]
		if len(data) < size {
			return nil, bad
		}
		u.Rects = append(u.Rects, Rect{image.Rect(x, y, x+w, y+h), data[:size:size]})
		data = data[size:]
	}
	if len(data) != 0 {
		return nil, bad
	}
	return u, nil
}

const (
	videoKey     = 1
	videoSharpen = 2
)

// MarshalVideo encodes an H.264 frame message into buf, reusing its storage.
// A non-nil sharpen section goes with it.
func MarshalVideo(buf []byte, seq uint32, w, h int, key bool, sharpen, frame []byte) []byte {
	le := binary.LittleEndian
	buf = append(buf[:0], kindVideo)
	buf = le.AppendUint32(buf, seq)
	buf = le.AppendUint16(buf, uint16(w))
	buf = le.AppendUint16(buf, uint16(h))
	flags := byte(0)
	if key {
		flags |= videoKey
	}
	if sharpen != nil {
		flags |= videoSharpen
	}
	buf = append(buf, flags)
	if sharpen != nil {
		buf = le.AppendUint32(buf, uint32(len(sharpen)))
		buf = append(buf, sharpen...)
	}
	return append(buf, frame...)
}

// Video is a decoded H.264 frame message.
type Video struct {
	Seq           uint32
	Width, Height int
	Key           bool
	Sharpen       []byte // the sharpen section, nil without one
	Frame         []byte // empty when the message only sharpens
}

// ParseVideo decodes an H.264 frame message. Frame and Sharpen point into
// data.
func ParseVideo(data []byte) (*Video, error) {
	bad := errors.New("stream: malformed video frame")
	if len(data) < 10 || data[0] != kindVideo {
		return nil, bad
	}
	le := binary.LittleEndian
	v := &Video{
		Seq:    le.Uint32(data[1:]),
		Width:  int(le.Uint16(data[5:])),
		Height: int(le.Uint16(data[7:])),
		Key:    data[9]&videoKey != 0,
		Frame:  data[10:],
	}
	if data[9]&videoSharpen != 0 {
		if len(v.Frame) < 4 {
			return nil, bad
		}
		n := int(le.Uint32(v.Frame))
		if len(v.Frame)-4 < n {
			return nil, bad
		}
		v.Sharpen = v.Frame[4 : 4+n : 4+n]
		v.Frame = v.Frame[4+n:]
	}
	return v, nil
}

package stream

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"runtime"
	"sync"
	"time"
)

// H.264 video keeps colour at half resolution (4:2:0), which blurs the
// edges of coloured text. A Sharpener puts the colour back: once a tile of
// the picture has been still for After it sends the tile losslessly as PNG,
// which viewers draw over the video until the tile changes again. Moving
// areas stay plain video, so this costs nothing while things move.
//
// A sharpen section rides in a video message (see MarshalVideo):
//
//	u8  flags                1 = clear every patch first
//	u16 count                patches to clear, each:
//	  u16 x, y, w, h
//	u16 count                patches to draw, each:
//	  u16 x, y, w, h
//	  u32 n
//	  n bytes                the PNG, exactly w×h pixels
//
// Coordinates are in video picture pixels.
type Sharpener struct {
	After     time.Duration // how long a tile stays still before it is sent
	MaxPixels int           // the most pixels one section sends, to keep messages small

	prev  []byte // last picture, tightly packed RGBA
	w, h  int
	tiles []sharpTile
	all   bool // viewers must drop every patch
	enc   png.Encoder
	pool  sync.Pool
}

type sharpTile struct {
	changed time.Time
	sent    bool // viewers have this tile's patch
	clear   bool // the patch went stale; viewers must drop it
}

// Note compares img, the picture video is about to show, with the last one.
// Patches over the tiles that changed are dropped in the next section. With
// full set (a new viewer, a new size) every patch is dropped.
func (s *Sharpener) Note(img *image.RGBA, full bool, now time.Time) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	cols, rows := (w+TileSize-1)/TileSize, (h+TileSize-1)/TileSize
	if full || w != s.w || h != s.h || s.prev == nil {
		s.w, s.h = w, h
		s.prev = make([]byte, w*h*4)
		s.tiles = make([]sharpTile, cols*rows)
		for i := range s.tiles {
			s.tiles[i].changed = now
		}
		s.all = true
		s.copyRows(img, 0, h, 0, w)
		return
	}
	for ty := range rows {
		for tx := range cols {
			x0, x1 := tx*TileSize, min((tx+1)*TileSize, w)
			y0, y1 := ty*TileSize, min((ty+1)*TileSize, h)
			if !s.differs(img, y0, y1, x0, x1) {
				continue
			}
			s.copyRows(img, y0, y1, x0, x1)
			t := &s.tiles[ty*cols+tx]
			t.changed = now
			if t.sent {
				t.sent, t.clear = false, true
			}
		}
	}
}

func (s *Sharpener) differs(img *image.RGBA, y0, y1, x0, x1 int) bool {
	for y := y0; y < y1; y++ {
		cur := img.Pix[y*img.Stride+x0*4 : y*img.Stride+x1*4]
		if !bytes.Equal(cur, s.prev[(y*s.w+x0)*4:(y*s.w+x1)*4]) {
			return true
		}
	}
	return false
}

func (s *Sharpener) copyRows(img *image.RGBA, y0, y1, x0, x1 int) {
	for y := y0; y < y1; y++ {
		copy(s.prev[(y*s.w+x0)*4:(y*s.w+x1)*4], img.Pix[y*img.Stride+x0*4:])
	}
}

// Section returns what viewers must change in their patches now: patches
// to drop since the last section, and new ones for tiles still for After.
// It returns nil when there is nothing to change.
func (s *Sharpener) Section(now time.Time) ([]byte, error) {
	if s.prev == nil {
		return nil, nil
	}
	cols, rows := (s.w+TileSize-1)/TileSize, (s.h+TileSize-1)/TileSize
	clears := s.strips(cols, rows, func(t *sharpTile) bool { return t.clear })
	budget := max(s.MaxPixels, TileSize*TileSize)
	draws := s.strips(cols, rows, func(t *sharpTile) bool {
		if t.sent || now.Sub(t.changed) < s.After || budget <= 0 {
			return false
		}
		budget -= TileSize * TileSize
		return true
	})
	if !s.all && len(clears) == 0 && len(draws) == 0 {
		return nil, nil
	}

	pngs := make([][]byte, len(draws))
	errs := make([]error, len(draws))
	var wg sync.WaitGroup
	next := make(chan int)
	s.enc.CompressionLevel = png.BestSpeed
	for range min(runtime.GOMAXPROCS(0), len(draws)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				pngs[i], errs[i] = s.encode(draws[i])
			}
		}()
	}
	for i := range draws {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	le := binary.LittleEndian
	var out []byte
	flags := byte(0)
	if s.all {
		flags = 1
	}
	out = append(out, flags)
	out = le.AppendUint16(out, uint16(len(clears)))
	for _, r := range clears {
		out = appendRect(out, r)
	}
	out = le.AppendUint16(out, uint16(len(draws)))
	for i, r := range draws {
		out = appendRect(out, r)
		out = le.AppendUint32(out, uint32(len(pngs[i])))
		out = append(out, pngs[i]...)
	}

	s.all = false
	for i := range s.tiles {
		s.tiles[i].clear = false
	}
	for _, r := range draws {
		for ty := r.Min.Y / TileSize; ty*TileSize < r.Max.Y; ty++ {
			for tx := r.Min.X / TileSize; tx*TileSize < r.Max.X; tx++ {
				s.tiles[ty*cols+tx].sent = true
			}
		}
	}
	return out, nil
}

// strips merges runs of tiles in a row that pick chooses into rectangles.
func (s *Sharpener) strips(cols, rows int, pick func(*sharpTile) bool) []image.Rectangle {
	var out []image.Rectangle
	for ty := range rows {
		for tx := 0; tx < cols; {
			if !pick(&s.tiles[ty*cols+tx]) {
				tx++
				continue
			}
			start := tx
			for tx++; tx < cols && pick(&s.tiles[ty*cols+tx]); tx++ {
			}
			out = append(out, image.Rect(start*TileSize, ty*TileSize, tx*TileSize, (ty+1)*TileSize).Intersect(image.Rect(0, 0, s.w, s.h)))
		}
	}
	return out
}

// encode compresses r of the last picture as an opaque PNG. Captures may
// leave alpha at zero, which would make the patch invisible.
func (s *Sharpener) encode(r image.Rectangle) ([]byte, error) {
	img, _ := s.pool.Get().(*image.RGBA)
	if img == nil || cap(img.Pix) < r.Dx()*r.Dy()*4 {
		img = &image.RGBA{Pix: make([]byte, TileSize*4*s.w)}
	}
	defer s.pool.Put(img)
	img.Pix, img.Stride, img.Rect = img.Pix[:r.Dx()*r.Dy()*4], r.Dx()*4, image.Rect(0, 0, r.Dx(), r.Dy())
	for y := range r.Dy() {
		row := img.Pix[y*img.Stride : (y+1)*img.Stride]
		copy(row, s.prev[((r.Min.Y+y)*s.w+r.Min.X)*4:])
		for i := 3; i < len(row); i += 4 {
			row[i] = 0xff
		}
	}
	var buf bytes.Buffer
	if err := s.enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func appendRect(b []byte, r image.Rectangle) []byte {
	le := binary.LittleEndian
	b = le.AppendUint16(b, uint16(r.Min.X))
	b = le.AppendUint16(b, uint16(r.Min.Y))
	b = le.AppendUint16(b, uint16(r.Dx()))
	return le.AppendUint16(b, uint16(r.Dy()))
}

// Patch is one lossless area of a sharpen section.
type Patch struct {
	image.Rectangle
	PNG []byte
}

// Sharpen is a parsed sharpen section.
type Sharpen struct {
	ClearAll bool
	Clear    []image.Rectangle
	Draw     []Patch
}

// ParseSharpen decodes a sharpen section. PNG slices point into data.
func ParseSharpen(data []byte) (*Sharpen, error) {
	bad := errors.New("stream: malformed sharpen section")
	le := binary.LittleEndian
	rect := func() (image.Rectangle, bool) {
		if len(data) < 8 {
			return image.Rectangle{}, false
		}
		x, y := int(le.Uint16(data)), int(le.Uint16(data[2:]))
		w, h := int(le.Uint16(data[4:])), int(le.Uint16(data[6:]))
		data = data[8:]
		return image.Rect(x, y, x+w, y+h), true
	}
	count := func() (int, bool) {
		if len(data) < 2 {
			return 0, false
		}
		n := int(le.Uint16(data))
		data = data[2:]
		return n, true
	}
	if len(data) < 1 {
		return nil, bad
	}
	sh := &Sharpen{ClearAll: data[0]&1 != 0}
	data = data[1:]
	n, ok := count()
	if !ok {
		return nil, bad
	}
	for range n {
		r, ok := rect()
		if !ok {
			return nil, bad
		}
		sh.Clear = append(sh.Clear, r)
	}
	if n, ok = count(); !ok {
		return nil, bad
	}
	for range n {
		r, ok := rect()
		if !ok || len(data) < 4 {
			return nil, bad
		}
		size := int(le.Uint32(data))
		data = data[4:]
		if len(data) < size {
			return nil, bad
		}
		sh.Draw = append(sh.Draw, Patch{r, data[:size:size]})
		data = data[size:]
	}
	if len(data) != 0 {
		return nil, bad
	}
	return sh, nil
}

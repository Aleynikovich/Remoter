package stream

import (
	"bytes"
	"image"
	"image/png"
	"testing"
	"time"
)

func TestSharpenStillTiles(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 200, 100))
	for i := range img.Pix {
		img.Pix[i] = byte(i * 7)
	}
	s := &Sharpener{After: time.Second, MaxPixels: 1 << 20}
	start := time.Now()
	s.Note(img, false, start)

	// Nothing has been still long enough: only the first section's
	// clear-all goes out.
	sec, err := s.Section(start)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := ParseSharpen(sec)
	if err != nil || !sh.ClearAll || len(sh.Draw) != 0 {
		t.Fatalf("first section = %+v, %v; want only clear-all", sh, err)
	}
	if sec, _ := s.Section(start); sec != nil {
		t.Fatalf("second section %v, want none", sec)
	}

	// Once still, every tile goes out losslessly and opaque.
	sec, err = s.Section(start.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	sh, err = ParseSharpen(sec)
	if err != nil {
		t.Fatal(err)
	}
	area := 0
	for _, p := range sh.Draw {
		area += p.Dx() * p.Dy()
		got, err := png.Decode(bytes.NewReader(p.PNG))
		if err != nil {
			t.Fatal(err)
		}
		for y := p.Min.Y; y < p.Max.Y; y++ {
			for x := p.Min.X; x < p.Max.X; x++ {
				r, g, b, a := got.At(x-p.Min.X, y-p.Min.Y).RGBA()
				o := img.RGBAAt(x, y)
				if byte(r>>8) != o.R || byte(g>>8) != o.G || byte(b>>8) != o.B || a != 0xffff {
					t.Fatalf("patch pixel %d,%d = %d %d %d %d, want %v opaque", x, y, r>>8, g>>8, b>>8, a>>8, o)
				}
			}
		}
	}
	if area != 200*100 {
		t.Fatalf("patches cover %d pixels, want %d", area, 200*100)
	}

	// A change drops the patch under it, and only that one.
	img.Pix[(70*200+130)*4]++
	s.Note(img, false, start.Add(2*time.Second))
	sec, _ = s.Section(start.Add(2 * time.Second))
	sh, err = ParseSharpen(sec)
	if err != nil {
		t.Fatal(err)
	}
	want := image.Rect(128, 64, 192, 100)
	if sh.ClearAll || len(sh.Clear) != 1 || sh.Clear[0] != want || len(sh.Draw) != 0 {
		t.Fatalf("after a change: %+v, want clear %v", sh, want)
	}
}

func TestSharpenBudget(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 640, 640))
	s := &Sharpener{MaxPixels: 10 * TileSize * TileSize}
	now := time.Now()
	s.Note(img, false, now)
	total := 0
	for range 20 {
		sec, err := s.Section(now)
		if err != nil {
			t.Fatal(err)
		}
		if sec == nil {
			break
		}
		sh, _ := ParseSharpen(sec)
		n := 0
		for _, p := range sh.Draw {
			n += p.Dx() * p.Dy()
		}
		if n > s.MaxPixels {
			t.Fatalf("section sent %d pixels, budget %d", n, s.MaxPixels)
		}
		total += n
	}
	if total != 640*640 {
		t.Fatalf("sent %d pixels in all, want %d", total, 640*640)
	}
}

func TestVideoWithSharpen(t *testing.T) {
	frame := []byte{0, 0, 0, 1, 0x65, 1, 2}
	sec := []byte{1, 0, 0, 0, 0}
	v, err := ParseVideo(MarshalVideo(nil, 7, 320, 240, true, sec, frame))
	if err != nil {
		t.Fatal(err)
	}
	if v.Seq != 7 || !v.Key || !bytes.Equal(v.Sharpen, sec) || !bytes.Equal(v.Frame, frame) {
		t.Fatalf("got %+v", v)
	}
	v, err = ParseVideo(MarshalVideo(nil, 8, 320, 240, false, nil, frame))
	if err != nil || v.Sharpen != nil || !bytes.Equal(v.Frame, frame) {
		t.Fatalf("without a section: %+v, %v", v, err)
	}
}

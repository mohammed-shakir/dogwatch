package web

import (
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"testing"
)

// The app icon is drawn here. To change it, edit the shapes and run
//
//	go test ./internal/web -run TestIcons -update
//
// which rewrites static/icon-*.png. Without -update the test checks that the
// committed files match the drawing, pixel for pixel.
var update = flag.Bool("update", false, "rewrite static/icon-*.png")

var (
	iconBackground = color.RGBA{0x2e, 0x6b, 0x5e, 0xff}
	iconPaw        = color.RGBA{0xf7, 0xf1, 0xe6, 0xff}
)

type ellipse struct{ cx, cy, rx, ry, deg float64 }

// A paw print on a unit square, y down, inside the central circle that
// Android's maskable icons keep (radius 0.4), so one drawing serves both.
var paw = []ellipse{
	{0.500, 0.640, 0.180, 0.150, 0},   // the pad
	{0.285, 0.450, 0.068, 0.092, -28}, // toes, left to right
	{0.412, 0.335, 0.072, 0.098, -10},
	{0.588, 0.335, 0.072, 0.098, 10},
	{0.715, 0.450, 0.068, 0.092, 28},
}

func (e ellipse) contains(x, y float64) bool {
	s, c := math.Sincos(e.deg * math.Pi / 180)
	dx, dy := x-e.cx, y-e.cy
	u := float64(dx*c + dy*s)
	v := float64(-dx*s + dy*c)
	return float64(u*u/(e.rx*e.rx))+float64(v*v/(e.ry*e.ry)) <= 1
}

// drawIcon renders the icon with 4x4 samples per pixel for smooth edges.
func drawIcon(size int) *image.RGBA {
	const n = 4
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	mix := func(a, b uint8, k int) uint8 { return uint8((int(a)*(n*n-k) + int(b)*k + n*n/2) / (n * n)) }
	for py := range size {
		for px := range size {
			k := 0
			for sy := range n {
				for sx := range n {
					x := (float64(px) + (float64(sx)+0.5)/n) / float64(size)
					y := (float64(py) + (float64(sy)+0.5)/n) / float64(size)
					for _, e := range paw {
						if e.contains(x, y) {
							k++
							break
						}
					}
				}
			}
			img.SetRGBA(px, py, color.RGBA{
				mix(iconBackground.R, iconPaw.R, k), mix(iconBackground.G, iconPaw.G, k), mix(iconBackground.B, iconPaw.B, k), 0xff,
			})
		}
	}
	return img
}

func TestIcons(t *testing.T) {
	for _, size := range []int{180, 192, 512} {
		path := fmt.Sprintf("static/icon-%d.png", size)
		want := drawIcon(size)
		if *update {
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := png.Encode(f, want); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("%v; run with -update to create it", err)
		}
		got, err := png.Decode(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got.Bounds() != want.Bounds() {
			t.Fatalf("%s is %v, want %v", path, got.Bounds(), want.Bounds())
		}
		for y := range size {
			for x := range size {
				if color.RGBAModel.Convert(got.At(x, y)) != want.At(x, y) {
					t.Fatalf("%s differs from the drawing at (%d, %d); run with -update", path, x, y)
				}
			}
		}
	}
}

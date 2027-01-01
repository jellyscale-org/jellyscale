package pictures

import (
	"image"
	"runtime"
	"sync"

	"golang.org/x/image/draw"
	"golang.org/x/image/math/f64"
)

// Scale draws src over the whole of dst with the Catmull-Rom kernel.
//
// It does not use draw.CatmullRom.Scale, which first keeps 32 bytes for every
// output column times every source row: 133 MiB to draw a 4K backdrop 1920
// wide. Transform with the same kernel draws a pixel at a time and keeps almost
// nothing, but takes several times as long on one core, so the cores share the
// rows.
func Scale(dst *image.RGBA, src image.Image) {
	from, to := src.Bounds(), dst.Bounds()
	x, y := float64(to.Dx())/float64(from.Dx()), float64(to.Dy())/float64(from.Dy())
	s2d := f64.Aff3{x, 0, float64(to.Min.X) - x*float64(from.Min.X), 0, y, float64(to.Min.Y) - y*float64(from.Min.Y)}

	var drawing sync.WaitGroup
	var once sync.Once
	var failed any
	bands := runtime.GOMAXPROCS(0)
	for band := range bands {
		rows := image.Rect(to.Min.X, to.Min.Y+to.Dy()*band/bands, to.Max.X, to.Min.Y+to.Dy()*(band+1)/bands)
		drawing.Go(func() {
			// A panic left here ends the process, past any recover of the caller's.
			defer func() {
				if r := recover(); r != nil {
					once.Do(func() { failed = r })
				}
			}()
			draw.CatmullRom.Transform(dst.SubImage(rows).(*image.RGBA), s2d, src, from, draw.Over, nil)
		})
	}
	drawing.Wait()
	if failed != nil {
		panic(failed)
	}
}

package main

import (
	"image"
	"image/color"
	"math"
)

func lyricsCover() image.Image {
	const size = 240
	art := image.NewRGBA(image.Rect(0, 0, size, size))
	ink := color.RGBA{17, 24, 55, 255}
	coral := color.RGBA{255, 91, 71, 255}
	gold := color.RGBA{255, 228, 149, 255}
	tide := color.RGBA{54, 166, 175, 255}
	mix := func(a, b color.RGBA, k float64) color.RGBA {
		k = min(1, max(0, k))
		blend := func(x, y uint8) uint8 { return uint8(float64(x)*(1-k) + float64(y)*k) }
		return color.RGBA{blend(a.R, b.R), blend(a.G, b.G), blend(a.B, b.B), 255}
	}
	for y := range size {
		v := float64(y) / size
		for x := range size {
			u := float64(x)/size - 0.5
			c := mix(ink, coral, v*2.4)
			if math.Hypot(u, v-0.39) < 0.245 {
				c = mix(gold, coral, (v-0.2)*2)
			}
			ridge := 0.64 - 0.52*math.Abs(u) + 0.026*math.Sin(27*u) + 0.015*math.Cos(58*u)
			if v > ridge-0.08 {
				c = mix(ink, coral, 0.32)
			}
			if v > ridge {
				c = ink
			}
			if v > 0.54 {
				d := v - 0.54
				wave := math.Sin(180*v+11*u) + math.Cos(83*v-25*u)
				c = mix(ink, tide, (0.46-d)*(1+0.65*wave))
				if math.Abs(u+0.046*wave) < 0.18-0.32*d+0.043*math.Cos(128*v) {
					c = mix(coral, gold, 0.4+0.5*wave-d)
				}
			}
			art.SetRGBA(x, y, c)
		}
	}
	return art
}

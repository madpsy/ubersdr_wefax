// quality.go — how much of a finished picture is chart rather than noise.
//
// A fax picture is sent a line at a time, and noise is independent from one
// line to the next, while anything on a chart (isobars, coastlines, text, the
// frame) carries on down the page.  So the picture is cut into tiles, and in
// each tile every line is compared with the line qualityLag below it; the
// score is the share of tiles where they clearly match.  Two clean-ups come
// first, each taken from a failure on real charts:
//
//   - The median of each pixel and the pixels above and below it.  Impulse
//     noise leaves short black streaks one line tall, which swamped the thin
//     isobars of a perfectly readable GYA chart; the median removes them and
//     leaves anything taller than a line.
//   - A short horizontal blur, so that a thin curved line still meets itself a
//     few lines further down after drifting sideways.
//
// Blank tiles (plain paper) say nothing either way and are left out.
//
// The classes were checked against 50 charts from one instance (GYA 4610,
// DWD 7880 and a weak station on 10555 kHz), each judged by eye: the ten that
// were garbage scored 0.12 at most, the ten that were partly readable 0.50 to
// 0.69, and the thirty worth keeping 0.77 or more.
package main

import "math"

const (
	qualityTileH   = 96  // lines per tile
	qualityTileW   = 192 // pixels per tile
	qualityLag     = 3   // lines between the two compared; past the median's reach
	qualityBlurR   = 4   // horizontal blur radius in pixels
	qualityTileCor = 0.3 // correlation a tile needs to count as chart

	// qualityPartial and qualityGood divide the score into the classes.
	qualityPartial = 0.30
	qualityGood    = 0.75
)

// Quality classes, as stored in the sidecar and offered by the gallery filter.
const (
	qualityClassGarbage = "garbage"
	qualityClassPartial = "partial"
	qualityClassGood    = "good"
)

// qualityClass names the class a score falls in.
func qualityClass(score float64) string {
	switch {
	case score < qualityPartial:
		return qualityClassGarbage
	case score < qualityGood:
		return qualityClassPartial
	default:
		return qualityClassGood
	}
}

// qualityRank orders the classes, worst first; unknown classes rank as good so
// that a record not yet scored is never hidden.
func qualityRank(class string) int {
	switch class {
	case qualityClassGarbage:
		return 0
	case qualityClassPartial:
		return 1
	default:
		return 2
	}
}

// chartQuality scores rows (greyscale, 0 = black) from 0 (noise) to 1 (chart
// throughout).  A picture too small to hold one tile, or blank throughout,
// scores 0.
func chartQuality(rows [][]byte) float64 {
	if len(rows) < qualityTileH || len(rows[0]) < qualityTileW {
		return 0
	}
	w := len(rows[0])
	for _, r := range rows {
		if len(r) != w {
			return 0
		}
	}
	b := qualityBlur(qualityMedian3(rows), qualityBlurR)

	var tiles, chart int
	for y := 0; y+qualityTileH <= len(b); y += qualityTileH {
		for x := 0; x+qualityTileW <= w; x += qualityTileW {
			c, ok := lagCorrelation(b, y, y+qualityTileH, x, x+qualityTileW, qualityLag)
			if !ok {
				continue // blank
			}
			tiles++
			if c > qualityTileCor {
				chart++
			}
		}
	}
	if tiles == 0 {
		return 0
	}
	return float64(chart) / float64(tiles)
}

// qualityMedian3 replaces each pixel by the median of itself and the pixels
// directly above and below.
func qualityMedian3(rows [][]byte) [][]byte {
	out := make([][]byte, len(rows))
	last := len(rows) - 1
	for y := range rows {
		a, b, c := rows[max(y-1, 0)], rows[y], rows[min(y+1, last)]
		o := make([]byte, len(b))
		for x := range b {
			p, q, r := a[x], b[x], c[x]
			if p > q {
				p, q = q, p
			}
			if q > r {
				q = r
			}
			if p > q {
				q = p
			}
			o[x] = q
		}
		out[y] = o
	}
	return out
}

// qualityBlur averages each row over 2r+1 pixels, wrapping at the edges as
// the fax line itself does.
func qualityBlur(rows [][]byte, r int) [][]float64 {
	out := make([][]float64, len(rows))
	n := float64(2*r + 1)
	for y, row := range rows {
		w := len(row)
		o := make([]float64, w)
		var acc float64
		for k := -r; k <= r; k++ {
			acc += float64(row[(k%w+w)%w])
		}
		for x := 0; x < w; x++ {
			o[x] = acc / n
			acc += float64(row[(x+r+1)%w]) - float64(row[((x-r)%w+w)%w])
		}
		out[y] = o
	}
	return out
}

// lagCorrelation is the correlation between each line of the tile and the
// line lag below it.  ok is false when either has no variance (blank paper).
func lagCorrelation(rows [][]float64, y0, y1, x0, x1, lag int) (c float64, ok bool) {
	var sa, sb, saa, sbb, sab, n float64
	for y := y0; y+lag < y1; y++ {
		a, b := rows[y], rows[y+lag]
		for x := x0; x < x1; x++ {
			p, q := a[x], b[x]
			sa += p
			sb += q
			saa += p * p
			sbb += q * q
			sab += p * q
			n++
		}
	}
	if n == 0 {
		return 0, false
	}
	ma, mb := sa/n, sb/n
	va, vb := saa/n-ma*ma, sbb/n-mb*mb
	if va < 1e-9 || vb < 1e-9 {
		return 0, false
	}
	return (sab/n - ma*mb) / math.Sqrt(va*vb), true
}

package main

// faxsim_test.go — synthetic radiofax transmissions and an HF channel model.
//
// This is the signal side of the offline sensitivity harness (the measuring
// side is sensitivity_test.go). It builds the audio a USB receiver would hand
// the decoder for a fax broadcast whose every pixel is known, then degrades it
// in controlled ways, so that a change to the decoder can be judged by numbers
// rather than by looking at whatever the bands happened to offer that day.
//
// The transmission follows the layout the decoder expects (which is ACfax's and
// hamfax's): a 300 Hz START tone, phasing lines that are black with a white
// pulse ending just after the line boundary, the image, a 450 Hz STOP tone, then
// black. Because the phasing convention is taken from the decoder itself, these
// tests show how sync degrades with noise; they are not evidence that the
// convention matches any particular station.

import (
	"math"
	"math/cmplx"
	"math/rand"
)

// faxSim holds the parameters shared by the generator and the decoder.
type faxSim struct {
	fs      int
	lpm     int
	width   int
	carrier float64
	dev     float64
	spl     int // samples per line
}

func newFaxSim(fs int) *faxSim {
	cfg := DefaultWEFAXConfig()
	return &faxSim{
		fs:      fs,
		lpm:     cfg.LPM,
		width:   cfg.ImageWidth,
		carrier: cfg.Carrier,
		dev:     cfg.Deviation,
		spl:     fs * 60 / cfg.LPM,
	}
}

// ---------------------------------------------------------------------------
// Test chart
// ---------------------------------------------------------------------------

func chartHash(a, b int) uint32 {
	h := uint32(a)*73856093 ^ uint32(b)*19349663
	h ^= h >> 13
	h *= 0x5bd1e995
	h ^= h >> 15
	return h
}

// testChart returns a deterministic chart and a mask of its line-art pixels.
//
// Left to right: a white margin and a black bar (which give the column profile
// a strong feature for measuring phasing), a grey wedge, resolution bars from
// 2 to 12 pixels per cycle, a "weather map" of thin black isobars and grid
// lines on white, a block of text-like glyphs, and a white margin. Real charts
// are mostly the last two kinds of content, which is why the mask -- the pixels
// that are pure black or white line art -- gets its own error rate.
func testChart(width, rows int) (pix [][]uint8, lineArt [][]bool) {
	type curve struct{ centre, amp, period, phase float64 }
	var curves []curve
	for i := 0; i < 9; i++ {
		curves = append(curves, curve{
			centre: 760 + float64(i)*85,
			amp:    25 + float64(i%4)*12,
			period: 70 + float64(i%3)*45,
			phase:  float64(i) * 1.1,
		})
	}
	curveX := func(c curve, y int) float64 {
		return c.centre + c.amp*math.Sin(2*math.Pi*float64(y)/c.period+c.phase)
	}
	barPeriods := []int{2, 3, 4, 5, 7, 10}

	pix = make([][]uint8, rows)
	lineArt = make([][]bool, rows)
	for y := 0; y < rows; y++ {
		row := make([]uint8, width)
		mask := make([]bool, width)
		for x := 0; x < width; x++ {
			v := uint8(255)
			art := false
			switch {
			case x < 40:
				// white margin
			case x < 80:
				v = 0
			case x < 400:
				if (y/40)%2 == 0 {
					v = uint8(((x - 80) / 20) * 17) // 16 steps
				} else {
					v = uint8((x - 80) * 255 / 319)
				}
			case x < 700:
				p := barPeriods[(x-400)/50]
				if (x-400)%p < p/2 || (p == 3 && (x-400)%3 == 0) {
					v = 0
				}
				art = true
			case x < 1500:
				art = true
				if (x-700)%100 == 0 || y%30 == 0 {
					v = 0
				}
				for _, c := range curves {
					a, b := curveX(c, y), curveX(c, y+1)
					if a > b {
						a, b = b, a
					}
					if float64(x) >= a-1 && float64(x) <= b+1 {
						v = 0
					}
				}
			case x < 1780:
				art = true
				cx, cy := (x-1500)/3, y/3
				if cy%10 < 7 && cx%6 < 5 && chartHash(cx, cy)%100 < 45 {
					v = 0
				}
			}
			row[x] = v
			mask[x] = art
		}
		pix[y] = row
		lineArt[y] = mask
	}
	return pix, lineArt
}

// ---------------------------------------------------------------------------
// Transmission
// ---------------------------------------------------------------------------

type txOpts struct {
	preSec       float64 // noise-only lead-in; deliberately not a whole number of lines
	startTone    bool
	phasingLines int
	stopTone     bool
	postSec      float64
}

// fullBroadcast is a complete transmission as a station sends it.
var fullBroadcast = txOpts{preSec: 4.137, startTone: true, phasingLines: 60, stopTone: true, postSec: 3}

// transmission is the complex (analytic) audio signal at unit amplitude, with
// the sample positions the measurements need. The signal is zero outside the
// broadcast, so that noise alone fills the lead-in and tail.
type transmission struct {
	sig        []complex128
	startBeg   int
	startEnd   int
	imageBeg   int
	imageLines int
	stopBeg    int
	stopEnd    int
}

func (s *faxSim) build(chart [][]uint8, o txOpts) *transmission {
	var v []float32 // video: -1 black .. +1 white
	tx := &transmission{imageLines: len(chart)}

	tone := func(hz, secs float64) {
		n := int(secs * float64(s.fs))
		for i := 0; i < n; i++ {
			if math.Sin(2*math.Pi*hz*float64(i)/float64(s.fs)) >= 0 {
				v = append(v, 1)
			} else {
				v = append(v, -1)
			}
		}
	}
	line := func(px func(x int) uint8) {
		for i := 0; i < s.spl; i++ {
			v = append(v, float32(px(i*s.width/s.spl))/127.5-1)
		}
	}

	pre := int(o.preSec * float64(s.fs))
	v = append(v, make([]float32, pre)...)
	sigBeg := pre

	if o.startTone {
		tx.startBeg = len(v)
		tone(300, 5)
		tx.startEnd = len(v)
	}
	// The pulse is 5% of the line, centred lineStartPastPulse before the
	// line start, as the decoder expects.
	edge := s.width * 25 / 1000
	for i := 0; i < o.phasingLines; i++ {
		line(func(x int) uint8 {
			if c := (x + lineStartPastPulse) % s.width; c < edge || c >= s.width-edge {
				return 255
			}
			return 0
		})
	}
	tx.imageBeg = len(v)
	for _, row := range chart {
		row := row
		line(func(x int) uint8 { return row[x] })
	}
	if o.stopTone {
		tx.stopBeg = len(v)
		tone(450, 5)
		tx.stopEnd = len(v)
		for i := 0; i < 10*s.fs; i++ {
			v = append(v, -1)
		}
	}
	sigEnd := len(v)
	v = append(v, make([]float32, int(o.postSec*float64(s.fs)))...)

	// A transmitter band-limits the video before it reaches the modulator; a
	// short triangular smoother stands in for that. Without it single-pixel
	// detail would put energy far outside any real fax signal.
	tx.sig = make([]complex128, len(v))
	phase := 0.0
	w := [5]float64{1, 2, 3, 2, 1}
	for n := sigBeg; n < sigEnd; n++ {
		acc, norm := 0.0, 0.0
		for k := -2; k <= 2; k++ {
			if m := n + k; m >= sigBeg && m < sigEnd {
				acc += w[k+2] * float64(v[m])
				norm += w[k+2]
			}
		}
		phase += 2 * math.Pi * (s.carrier + s.dev*acc/norm) / float64(s.fs)
		if phase > 2*math.Pi {
			phase -= 2 * math.Pi
		}
		tx.sig[n] = cmplx.Rect(1, phase)
	}
	return tx
}

// ---------------------------------------------------------------------------
// Channel
// ---------------------------------------------------------------------------

const (
	fadeNone = iota
	fadeFlat
	fadeTwoPath
)

// chanCfg describes what happens between the transmitter and the decoder.
type chanCfg struct {
	name string

	// snrDB is signal power over the noise power in refNoiseBW. For a fading
	// channel it is the long-term average, so individual fades go far below it.
	snrDB    float64
	noSignal bool // noise (and any interference) only

	fade      int
	dopplerHz float64 // two-sided Doppler spread of each path
	delayMs   float64 // second path's delay (fadeTwoPath)

	offsetHz float64 // mistuning

	impulsesPerSec float64 // static crashes
	impulseDB      float64 // burst rms relative to the signal's

	toneHz float64 // steady interfering carrier, in audio
	toneDB float64 // relative to the signal
}

// refNoiseBW is the bandwidth SNR figures are quoted in, the usual HF
// convention.
const refNoiseBW = 2500.0

// pcmGain puts the unit-amplitude signal well inside int16 so that noise 10 dB
// above it still only clips on its far tail.
const pcmGain = 2000.0

// fader is a complex Gaussian process with a Gaussian Doppler spectrum (the
// Watterson model's tap), generated at a low rate and interpolated.
type fader struct {
	g    []complex128
	step float64
}

func newFader(n, fs int, spreadHz float64, rng *rand.Rand) *fader {
	const rate = 100.0
	sigmaK := rate / (math.Pi * spreadHz) // 1/(2*pi*(spread/2)) seconds, in fader samples
	half := int(math.Ceil(4 * sigmaK))
	h := make([]float64, 2*half+1)
	energy := 0.0
	for k := range h {
		d := float64(k-half) / sigmaK
		h[k] = math.Exp(-d * d / 2)
		energy += h[k] * h[k]
	}
	m := int(float64(n)/float64(fs)*rate) + 3
	w := make([]complex128, m+2*half)
	for i := range w {
		w[i] = complex(rng.NormFloat64(), rng.NormFloat64())
	}
	scale := 1 / math.Sqrt(2*energy)
	g := make([]complex128, m)
	for i := range g {
		var acc complex128
		for k, hk := range h {
			acc += complex(hk, 0) * w[i+k]
		}
		g[i] = acc * complex(scale, 0)
	}
	return &fader{g: g, step: float64(fs) / rate}
}

func (f *fader) at(i int) complex128 {
	pos := float64(i) / f.step
	k := int(pos)
	frac := complex(pos-float64(k), 0)
	return f.g[k]*(1-frac) + f.g[k+1]*frac
}

// designBandpass returns a Hamming-windowed linear-phase band-pass filter.
func designBandpass(fs int, lo, hi float64, taps int) []float64 {
	h := make([]float64, taps)
	mid := (taps - 1) / 2
	for k := range h {
		m := float64(k - mid)
		var v float64
		if k == mid {
			v = 2 * (hi - lo) / float64(fs)
		} else {
			v = (math.Sin(2*math.Pi*hi*m/float64(fs)) - math.Sin(2*math.Pi*lo*m/float64(fs))) / (math.Pi * m)
		}
		h[k] = v * (0.54 - 0.46*math.Cos(2*math.Pi*float64(k)/float64(taps-1)))
	}
	return h
}

// apply passes a transmission through the channel and returns what the
// decoder is fed: mono 16-bit audio after a receiver's SSB filter.
func (c chanCfg) apply(tx *transmission, fs int, rng *rand.Rand) []int16 {
	n := len(tx.sig)
	y := make([]float64, n)

	if !c.noSignal {
		var f1, f2 *fader
		delay := 0
		switch c.fade {
		case fadeFlat:
			f1 = newFader(n, fs, c.dopplerHz, rng)
		case fadeTwoPath:
			f1 = newFader(n, fs, c.dopplerHz, rng)
			f2 = newFader(n, fs, c.dopplerHz, rng)
			delay = int(math.Round(c.delayMs * float64(fs) / 1000))
		}
		rot := 2 * math.Pi * c.offsetHz / float64(fs)
		for i := 0; i < n; i++ {
			z := tx.sig[i]
			switch c.fade {
			case fadeFlat:
				z *= f1.at(i)
			case fadeTwoPath:
				z *= f1.at(i)
				if i >= delay {
					z += tx.sig[i-delay] * f2.at(i)
				}
				z *= complex(math.Sqrt(0.5), 0)
			}
			if c.offsetHz != 0 {
				z *= cmplx.Rect(1, rot*float64(i))
			}
			y[i] = real(z)
		}
	}

	// White noise over the whole Nyquist band; the receive filter below is
	// what limits it, as it does on air.
	sigma := math.Sqrt(0.5 / math.Pow(10, c.snrDB/10) * (float64(fs) / 2) / refNoiseBW)
	for i := range y {
		y[i] += sigma * rng.NormFloat64()
	}

	if c.impulsesPerSec > 0 {
		rms := math.Sqrt(0.5) * math.Pow(10, c.impulseDB/20)
		bursts := int(c.impulsesPerSec * float64(n) / float64(fs))
		for b := 0; b < bursts; b++ {
			at := rng.Intn(n)
			length := int((0.002 + 0.006*rng.Float64()) * float64(fs))
			for i := at; i < at+length && i < n; i++ {
				y[i] += rms * rng.NormFloat64()
			}
		}
	}

	if c.toneHz > 0 {
		amp := math.Pow(10, c.toneDB/20)
		ph := 2 * math.Pi * rng.Float64()
		for i := range y {
			y[i] += amp * math.Cos(2*math.Pi*c.toneHz*float64(i)/float64(fs)+ph)
		}
	}

	h := designBandpass(fs, 300, 2800, 127)
	half := (len(h) - 1) / 2
	out := make([]int16, n)
	for i := range out {
		acc := 0.0
		lo, hi := i-half, i+half
		if lo < 0 {
			lo = 0
		}
		if hi >= n {
			hi = n - 1
		}
		for m := lo; m <= hi; m++ {
			acc += y[m] * h[i-m+half]
		}
		acc *= pcmGain
		if acc > 32767 {
			acc = 32767
		} else if acc < -32768 {
			acc = -32768
		}
		out[i] = int16(acc)
	}
	return out
}

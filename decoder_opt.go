package main

// decoder_opt.go — replacements for two stages of the original decoder: the
// demodulator and the START/STOP tone detector.
//
// They were written against the measurements of the offline harness in
// sensitivity_test.go and checked against recordings off air, and
// DefaultWEFAXConfig uses them. The stages they replace are still in decoder.go
// and still selectable through WEFAXConfig, because the harness needs the
// original decoder to measure against.

import (
	"math"
	"math/cmplx"
	"sort"
)

// ---------------------------------------------------------------------------
// Weighted demodulator
// ---------------------------------------------------------------------------

// softLimit is how far above its running average a sample's power may count.
// Without it a static crash, being the strongest thing in the passband, would
// be given the most say over the pixels it lands on.
const softLimit = 3.0

// weightedDemod is an FM demodulator for the fax subcarrier.
//
// The original demodulator normalises every sample to unit amplitude and
// differences the phase, so a sample taken at the bottom of a fade or a noise
// dip -- where the phase is close to random -- counts for exactly as much as a
// clean one. Those samples are where FM "clicks" come from. Here the product of
// each sample with the conjugate of the one before, whose angle is the same
// phase step but whose length is the signal power, is summed over a short
// window before the angle is taken. Weak samples then contribute little, and
// the frequency read out is the power-weighted one.
//
// The pre-detection low-pass can also be designed for the actual sample rate.
// The original's 17 fixed taps are about +-1000 Hz wide at 8 kHz but +-1550 Hz
// at the 12 kHz UberSDR delivers.
type weightedDemod struct {
	fs, dev float64

	loStep, loPhase float64

	taps       []float64
	bufI, bufQ []float64
	pos        int

	prev complex128
	avg  float64 // running mean of the (limited) lag-product magnitude
	beta float64

	win    []float64
	lag    []complex128
	lagPos int

	// tap, when tapDecim is set, collects every tapDecim-th baseband sample of
	// the line just demodulated, for the audio-domain tone detector.
	tapDecim int
	tap      []complex128
}

func newWeightedDemod(fs, carrier, dev float64, legacyTaps []float64, preFilterHz float64, smoothSamples int) *weightedDemod {
	w := &weightedDemod{
		fs:     fs,
		dev:    dev,
		loStep: 2 * math.Pi * carrier / fs,
		beta:   1 / (0.1 * fs),
	}

	if preFilterHz > 0 {
		half := int(fs / 400)
		w.taps = make([]float64, 2*half+1)
		for k := range w.taps {
			m := float64(k - half)
			v := 2 * preFilterHz / fs
			if m != 0 {
				v = math.Sin(2*math.Pi*preFilterHz*m/fs) / (math.Pi * m)
			}
			w.taps[k] = v * (0.54 - 0.46*math.Cos(2*math.Pi*float64(k)/float64(2*half)))
		}
	} else {
		w.taps = append([]float64(nil), legacyTaps...)
	}
	sum := 0.0
	for _, t := range w.taps {
		sum += t
	}
	for k := range w.taps {
		w.taps[k] /= sum
	}
	w.bufI = make([]float64, len(w.taps))
	w.bufQ = make([]float64, len(w.taps))

	if smoothSamples < 1 {
		smoothSamples = 1
	}
	w.win = make([]float64, smoothSamples)
	for k := range w.win {
		w.win[k] = 1 - math.Abs(float64(2*k-(smoothSamples-1)))/float64(smoothSamples+1)
	}
	w.lag = make([]complex128, smoothSamples)
	return w
}

// process demodulates samples into out, one grey level per sample.
func (w *weightedDemod) process(samples []int16, out []uint8) {
	n := len(w.taps)
	w.tap = w.tap[:0]
	for i, s := range samples {
		x := float64(s) / 32768.0
		sin, cos := math.Sincos(w.loPhase)
		w.loPhase += w.loStep
		if w.loPhase > 2*math.Pi {
			w.loPhase -= 2 * math.Pi
		}

		w.bufI[w.pos] = x * cos
		w.bufQ[w.pos] = -x * sin
		w.pos++
		if w.pos == n {
			w.pos = 0
		}
		var zi, zq float64
		idx := w.pos
		for _, t := range w.taps {
			zi += t * w.bufI[idx]
			zq += t * w.bufQ[idx]
			idx++
			if idx == n {
				idx = 0
			}
		}
		z := complex(zi, zq)
		if w.tapDecim > 0 && i%w.tapDecim == 0 {
			w.tap = append(w.tap, z)
		}

		r := z * complex(real(w.prev), -imag(w.prev))
		w.prev = z
		mag := math.Sqrt(real(r)*real(r) + imag(r)*imag(r))
		if limit := softLimit * w.avg; w.avg > 0 && mag > limit {
			r *= complex(limit/mag, 0)
			mag = limit
		}
		w.avg += w.beta * (mag - w.avg)

		w.lag[w.lagPos] = r
		w.lagPos++
		if w.lagPos == len(w.lag) {
			w.lagPos = 0
		}
		var acc complex128
		idx = w.lagPos
		for _, wk := range w.win {
			acc += complex(wk, 0) * w.lag[idx]
			idx++
			if idx == len(w.lag) {
				idx = 0
			}
		}

		freq := math.Atan2(imag(acc), real(acc)) * w.fs / (2 * math.Pi)
		pixel := int((freq/w.dev/2 + 0.5) * 255.0)
		if pixel < 0 {
			pixel = 0
		} else if pixel > 255 {
			pixel = 255
		}
		out[i] = uint8(pixel)
	}
}

// ---------------------------------------------------------------------------
// Robust START/STOP detection
// ---------------------------------------------------------------------------

// A line carries a tone when the tone's power is toneLineRatio times the mean
// of its neighbours' and is also toneLineShare of everything in the line. A
// tone is established when toneLinesInWin of the last toneWindow lines carry
// it.
//
// The two per-line tests reject different things. Noise has no peak, so it
// fails the first however strong it is. Picture content does have peaks -- a
// chart recorded from GYA had a run of lines with strong content at exactly
// 300 Hz, enough to start a picture in the middle of one before the second
// test existed -- but a picture spreads its power across the spectrum, where
// a tone is nearly all of the line. Measured on recordings of GYA and DWD, no
// line of picture or noise put more than 5% of its power in either tone's bin,
// while the stations' own tones held 30% to 90% of it. Synthetic tones stay
// above the 4% asked for here down to an SNR of about -3 dB, which is already
// below where a picture is worth having.
const (
	toneWindow     = 8
	toneLineRatio  = 4.0
	toneLineShare  = 0.04
	toneLinesInWin = 5
)

// toneRefOffsets are where the noise around each tone is measured, in Hz
// either side of it. They are whole multiples of the line rate, so a tone that
// fills the line contributes nothing to them.
var toneRefOffsets = []float64{30, 40, 50, 60, 70, 80}

// toneDetector decides whether the START or STOP tone is present.
//
// The original test compares the tone's amplitude in each line with a fixed
// number and wants several consecutive lines to agree. Two things go wrong
// with that as the signal weakens. Noise alone crosses the fixed number, so
// lines of picture are typed as START or STOP and dropped (one in seven at
// 0 dB SNR, more below), which tears the picture vertically. And one missed
// line in the middle of a real tone undoes the run, so STOP is lost.
//
// Here the tone is compared with the power at neighbouring frequencies, which
// is noise and picture in the same measure, and the decision is taken over the
// last few lines. Noise cannot pass however strong it is, a missed line costs
// one vote rather than the whole run, and a line is typed as tone only while
// the tone has actually been established.
type toneDetector struct {
	decim, n int
	buf      []float64

	// One table per analysed frequency: the tone itself, then its references.
	startCos, startSin [][]float64
	stopCos, stopSin   [][]float64

	ring [toneWindow]toneLine
	pos  int
}

type toneLine struct{ start, stop bool }

func newToneDetector(fs float64, samplesPerLine int, startHz, stopHz float64) *toneDetector {
	td := &toneDetector{decim: int(fs / 3000)}
	if td.decim < 1 {
		td.decim = 1
	}
	td.n = samplesPerLine / td.decim
	td.buf = make([]float64, td.n)

	tables := func(centre float64) (cs, sn [][]float64) {
		freqs := []float64{centre}
		for _, off := range toneRefOffsets {
			freqs = append(freqs, centre-off, centre+off)
		}
		for _, f := range freqs {
			c := make([]float64, td.n)
			s := make([]float64, td.n)
			step := 2 * math.Pi * f * float64(td.decim) / fs
			for i := range c {
				s[i], c[i] = math.Sincos(step * float64(i))
			}
			cs = append(cs, c)
			sn = append(sn, s)
		}
		return cs, sn
	}
	td.startCos, td.startSin = tables(startHz)
	td.stopCos, td.stopSin = tables(stopHz)
	return td
}

// measure returns the power at the tone and the mean power at its references.
func (td *toneDetector) measure(cs, sn [][]float64) (tone, ref float64) {
	for f := range cs {
		var re, im float64
		c, s := cs[f], sn[f]
		for i, x := range td.buf {
			re += x * c[i]
			im += x * s[i]
		}
		if p := re*re + im*im; f == 0 {
			tone = p
		} else {
			ref += p
		}
	}
	return tone, ref / float64(len(cs)-1)
}

// line takes one demodulated line and returns what it is.
func (td *toneDetector) line(demod []uint8) HeaderType {
	mean := 0.0
	for i := range td.buf {
		acc := 0.0
		for _, v := range demod[i*td.decim : (i+1)*td.decim] {
			acc += float64(v)
		}
		td.buf[i] = acc
		mean += acc
	}
	mean /= float64(td.n)
	for i := range td.buf {
		td.buf[i] -= mean
	}

	power := 0.0
	for _, x := range td.buf {
		power += x * x
	}
	// A sinusoid of amplitude A over n points has a bin power of (A*n/2)^2 and
	// a share of the line's power of A^2/2 over the mean square.
	carries := func(cs, sn [][]float64) bool {
		tone, ref := td.measure(cs, sn)
		return tone > toneLineRatio*ref && 2*tone/float64(td.n) > toneLineShare*power
	}
	cur := toneLine{carries(td.startCos, td.startSin), carries(td.stopCos, td.stopSin)}
	td.ring[td.pos] = cur
	td.pos = (td.pos + 1) % toneWindow

	startLines, stopLines := 0, 0
	for _, l := range td.ring {
		if l.start {
			startLines++
		}
		if l.stop {
			stopLines++
		}
	}
	isStart := cur.start && startLines >= toneLinesInWin
	isStop := cur.stop && stopLines >= toneLinesInWin
	switch {
	case isStart && (!isStop || startLines >= stopLines):
		return HeaderStart
	case isStop:
		return HeaderStop
	}
	return HeaderImage
}

// ---------------------------------------------------------------------------
// START/STOP detection in the audio
// ---------------------------------------------------------------------------

const (
	combWindow   = 8    // half-second steps the spectrum is summed over
	combRatio    = 6.0  // each key line over the noise floor, across the window
	combNowRatio = 2.0  // the same in the newest block, for the tone to be present now
	combSearchHz = 40.0 // mistuning the pattern is searched over, either way
	combBandHz   = 750.0

	// The least share of all the signal power in the band that each key line
	// must hold. Off air the side lines of START hold 13% to 19% each, those
	// of STOP 18% to 24%, and STOP's centre line 44% to 54%.
	combSideShare   = 0.07
	combCentreShare = 0.20

	// A path can spread each of the tone's lines over tens of hertz: GYA on
	// 4610 kHz one evening put the 1900 Hz line between 1884 and 1917 Hz,
	// leaving no three bins with more than 4% of the tone's power. Each line
	// is therefore also measured over +-combSpreadHz, where a line in excess
	// of combWideRatio times the noise around it counts as clear of it, and
	// the shares are judged on that measure.
	combSpreadHz     = 25.0
	combWideRatio    = 1.0 // excess over the noise, so 2x the noise in all
	combWideNowRatio = 1.6

	// The lower quartile of the summed noise spectrum over its mean: 0.74 for
	// white noise, 0.69 measured on the noise of an empty channel.
	combQuartile  = 0.72
	combBlockSecs = 1.0
)

// combDetector finds the START and STOP tones in the audio itself.
//
// toneDetector looks for them in the demodulated picture signal, and an FM
// demodulator below its threshold has little left to show: by an SNR of -6 dB
// the tone is about 1% of what comes out. But the tone as transmitted is a
// carrier frequency-modulated by a square wave, which is a strictly periodic
// signal: all of its power sits in a handful of spectral lines, at the centre
// frequency and at multiples of the tone frequency either side. A second of
// audio resolves those lines to under 1 Hz, against noise spread over 2.5 kHz,
// and that is some 30 dB of advantage the demodulator never gets to use.
//
// The test is for the pattern, not for a line. The first lines either side of
// the centre must each stand clear of the noise and each hold its share of all
// the signal power in the passband, and for STOP so must the centre line, which
// is its strongest. Asking it of every line separately is what matters. Three
// things off air have one strong line with faint company at the right spacing,
// and a test on the lines' combined power would take each for a tone: the
// phasing lines (a black carrier, with the white pulse's sidebands every 2 Hz),
// a picture (a carrier at white), and the idle carrier GYA sends between
// charts, which has sidebands 300 Hz either side at a thousandth of its power.
//
// It reads the complex baseband the demodulator has already made, decimated,
// so it costs one small FFT per line. The pattern is searched over
// +-combSearchHz of mistuning.
type combDetector struct {
	n      int // FFT size
	binHz  float64
	per    int // baseband samples per line
	block  []complex128
	win    []float64
	cx     []complex128
	gain   []float64 // undoes the pre-detection filter's roll-off, per bin
	spec   [combWindow][]float64
	pos    int
	filled int
	acc    []float64
	prefix []float64
	sorted []float64
	bandLo int // bins either side of the centre that are examined
}

func newCombDetector(fs float64, samplesPerLine int, w *weightedDemod) *combDetector {
	decim := int(fs / 3000)
	if decim < 1 {
		decim = 1
	}
	w.tapDecim = decim
	fd := fs / float64(decim)
	blockLen := int(combBlockSecs * fd)
	n := 1
	for n < blockLen {
		n <<= 1
	}
	c := &combDetector{
		n:     n,
		binHz: fd / float64(n),
		per:   (samplesPerLine + decim - 1) / decim,
		block: make([]complex128, blockLen),
		win:   make([]float64, blockLen),
		cx:    make([]complex128, n),
		gain:  make([]float64, n),
		acc:   make([]float64, n),
	}
	for i := range c.win {
		c.win[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(blockLen))
	}
	for i := range c.spec {
		c.spec[i] = make([]float64, n)
	}
	c.bandLo = int(combBandHz / c.binHz)
	for k := -c.bandLo; k <= c.bandLo; k++ {
		f := float64(k) * c.binHz
		var re, im float64
		for j, t := range w.taps {
			s, co := math.Sincos(2 * math.Pi * f * float64(j) / fs)
			re += t * co
			im -= t * s
		}
		c.gain[(k+n)%n] = 1 / (re*re + im*im)
	}
	c.sorted = make([]float64, 0, 2*c.bandLo+1)
	return c
}

// tooth returns the power in the three bins around bin k of spectrum p.
func (c *combDetector) tooth(p []float64, k int) float64 {
	n := c.n
	return p[(k-1+n)%n] + p[(k+n)%n] + p[(k+1+n)%n]
}

// line takes the baseband samples of one line and returns what the audio of
// the last few seconds says is being sent, for the standard 300 Hz START and
// 450 Hz STOP.
func (c *combDetector) line(z []complex128) HeaderType {
	return c.lineFor(z, 300, 450)
}

func (c *combDetector) lineFor(z []complex128, startHz, stopHz float64) HeaderType {
	// Slide the block along by one line.
	if len(z) >= len(c.block) {
		copy(c.block, z[len(z)-len(c.block):])
	} else {
		copy(c.block, c.block[len(z):])
		copy(c.block[len(c.block)-len(z):], z)
	}
	for i := range c.cx {
		c.cx[i] = 0
	}
	for i, v := range c.block {
		c.cx[i] = v * complex(c.win[i], 0)
	}
	fftRadix2(c.cx)

	cur := c.spec[c.pos]
	for k := -c.bandLo; k <= c.bandLo; k++ {
		i := (k + c.n) % c.n
		p := (real(c.cx[i])*real(c.cx[i]) + imag(c.cx[i])*imag(c.cx[i])) * c.gain[i]
		c.acc[i] += p - cur[i]
		cur[i] = p
	}
	c.pos = (c.pos + 1) % combWindow

	if c.filled < combWindow {
		c.filled++
		return HeaderImage
	}

	// The noise floor is the lower quartile of the summed spectrum: a tone
	// leaves nearly every bin as noise, and a picture, which does not, only
	// raises the floor and so counts against itself.
	c.sorted = c.sorted[:0]
	total := 0.0
	for k := -c.bandLo; k <= c.bandLo; k++ {
		v := c.acc[(k+c.n)%c.n]
		c.sorted = append(c.sorted, v)
		total += v
	}
	sort.Float64s(c.sorted)
	noise := c.sorted[len(c.sorted)/4] / combQuartile
	if noise <= 0 {
		return HeaderImage
	}
	signal := total - noise*float64(len(c.sorted))

	search := int(combSearchHz / c.binHz)
	floor := 3 * noise // a narrow tooth is three bins
	spread := int(combSpreadHz / c.binHz)
	wideBins := float64(2*spread + 1)

	// Running sums of the summed spectrum, so that a wide tooth costs two
	// lookups. Index j holds the bins from -bandLo up to j-bandLo-1.
	c.prefix = c.prefix[:0]
	run := 0.0
	c.prefix = append(c.prefix, 0)
	for k := -c.bandLo; k <= c.bandLo; k++ {
		run += c.acc[(k+c.n)%c.n]
		c.prefix = append(c.prefix, run)
	}
	span := func(a, b int) float64 { // bins a to b-1
		return c.prefix[b+c.bandLo] - c.prefix[a+c.bandLo]
	}
	// wide returns a line's power over +-spread bins in excess of the noise,
	// and that noise. The noise is read from either side of the line, out to
	// three times as far, because the band is not flat: a receiver's filter
	// and the atmosphere both colour it, and measured against the band's
	// quietest quarter a wide tooth of nothing but noise can stand well clear.
	wide := func(k int) (excess, noise float64) {
		in := span(k-spread, k+spread+1)
		out := span(k-3*spread, k-spread) + span(k+spread+1, k+3*spread+1)
		noise = out / float64(4*spread) * wideBins
		return in - noise, noise
	}

	test := func(toneHz float64, needCentre bool) (score float64, now bool) {
		step := int(math.Round(toneHz / c.binHz))
		if step+search+3*spread+1 > c.bandLo {
			return 0, false
		}
		bestK := 0
		for k := -search; k <= search; k++ {
			lo, mid, hi := c.tooth(c.acc, k-step), c.tooth(c.acc, k), c.tooth(c.acc, k+step)
			wlo, nlo := wide(k - step)
			wmid, nmid := wide(k)
			whi, nhi := wide(k + step)

			// Clear of the noise: either the narrow teeth, for a line as
			// sharp as it was sent, or the wide ones, for a line the path has
			// spread over a few tens of hertz.
			m := math.Min(lo, hi)
			wideClear := wlo >= combWideRatio*nlo && whi >= combWideRatio*nhi
			if needCentre {
				m = math.Min(m, mid)
				wideClear = wideClear && wmid >= combWideRatio*nmid
			}
			if m < combRatio*floor && !wideClear {
				continue
			}
			// Each line's share of the signal is judged on the wide teeth,
			// which hold all of a line whether or not it has been spread.
			// The signal power is the band's total less the noise estimate,
			// and at the bottom of the detector's range that difference is
			// smaller than the estimate's own error. What the pattern itself
			// holds is a lower bound that needs no estimate.
			pattern := math.Max(wlo, 0) + math.Max(whi, 0) + math.Max(wmid, 0)
			all := math.Max(signal, pattern)
			if math.Min(wlo, whi) < combSideShare*all || (needCentre && wmid < combCentreShare*all) {
				continue
			}
			if sc := pattern / all; sc > score {
				score, bestK = sc, k
			}
		}
		if score == 0 {
			return 0, false
		}
		// Is it still there in the newest block?
		newest := c.spec[(c.pos+combWindow-1)%combWindow]
		m := math.Min(c.tooth(newest, bestK-step), c.tooth(newest, bestK+step))
		if needCentre {
			m = math.Min(m, c.tooth(newest, bestK))
		}
		if m >= combNowRatio*floor/combWindow {
			return score, true
		}
		// The same for a spread line: over the wide tooth, against the
		// newest block's own surroundings.
		clear := func(k int) bool {
			var in, out float64
			for j := k - 3*spread; j <= k+3*spread; j++ {
				v := newest[(j+c.n)%c.n]
				if j < k-spread || j > k+spread {
					out += v
				} else {
					in += v
				}
			}
			return in >= combWideNowRatio*out/float64(4*spread)*wideBins
		}
		ok := clear(bestK-step) && clear(bestK+step)
		if needCentre {
			ok = ok && clear(bestK)
		}
		return score, ok
	}
	startS, startNow := test(startHz, false)
	stopS, stopNow := test(stopHz, true)
	switch {
	case startNow && (!stopNow || startS >= stopS):
		return HeaderStart
	case stopNow:
		return HeaderStop
	}
	return HeaderImage
}

// ---------------------------------------------------------------------------
// Phasing from the averaged line
// ---------------------------------------------------------------------------

// averagedPhasingPosition returns where the line starts, given the sum of the
// phasing lines sample by sample.
//
// The original measures the white pulse's position in each phasing line and
// takes the median, which works until the single lines stop being readable:
// with noise added to recordings off air it was misplacing pictures at an SNR
// of -6 dB, by which point the audio-domain tone detector had no trouble
// finding the broadcast. But the pulse falls in the same place on every line,
// and the noise does not. Adding the lines together first, then looking for
// the pulse once, uses all forty-odd lines' worth of signal for a single
// decision instead of spending it on forty poor ones.
//
// The search is the original's: the brightest window 7% of a line wide, under
// a triangular weight, and the line starts at its centre. Also returned is how
// far the winning window stands above the rest, in standard deviations of the
// windows' scores, which says whether there was a pulse to find at all.
func averagedPhasingPosition(sum []float64) (pos int, sigmas float64) {
	spl := len(sum)
	n := int(float64(spl) * 0.07)
	best, bestPos := math.Inf(-1), 0
	var s1, s2 float64
	for i := 0; i < spl; i++ {
		total := 0.0
		for j := 0; j < n; j++ {
			idx := i + j
			if idx >= spl {
				idx -= spl
			}
			total += float64(n/2-absInt(j-n/2)) * sum[idx]
		}
		s1 += total
		s2 += total * total
		if total > best {
			best, bestPos = total, i
		}
	}
	mean := s1 / float64(spl)
	if sd := math.Sqrt(s2/float64(spl) - mean*mean); sd > 0 {
		sigmas = (best - mean) / sd
	}
	return (bestPos + n/2) % spl, sigmas
}

// phasingSureZ is how far the pulse must stand out for the averaged phasing to
// be reported as good. A real pulse scores 4.9 on a clean signal (it cannot
// score much more: the pulse is a twentieth of the line, and its own windows
// are part of the spread it is measured against) and still 4.4 or more with
// noise added to an SNR of -9 dB. With no pulse there, the same sum over 38
// lines of picture scored 1.1 to 1.4, and over 38 lines of noise 1.9 to 2.6.
const phasingSureZ = 3.8

// ---------------------------------------------------------------------------
// Weak-signal demodulator
// ---------------------------------------------------------------------------

const (
	softStates = 5 // grey levels the picture is modelled as, black to white
	softLength = 4 // baseband samples each tone correlation runs over (about 1.3 ms)

	// The darkening of uncertain greys (WEFAXConfig.SoftGamma) is applied in
	// full down to a metered SNR of softGammaFullDB and not at all below
	// softGammaNoneDB. Past that point the demodulator is unsure of everything,
	// and darkening what it is unsure of turns the whole page grey.
	softGammaFullDB = -5.0
	softGammaNoneDB = -8.0
)

// softDemod is a second demodulator, for when the signal is too weak for the
// first.
//
// A frequency discriminator asks of every sample "what frequency is this?",
// and below about 6 dB SNR the honest answer is mostly noise: the picture
// breaks up into speckle well before the signal itself is gone. This asks a
// different question, one a weak signal can still answer: given that a chart
// is made of runs of black and runs of white, which is this stretch of the
// line? It correlates the baseband against a tone at each of a few grey levels
// over a millisecond or so, which is where the evidence is, and then finds the
// most probable sequence of levels along the line given that a level usually
// persists from one sample to the next (the forward-backward algorithm on a
// hidden Markov model). The evidence of the lines above and below is counted
// in at half weight, since features in a chart seldom end on a single line.
//
// The effect is that the integration time adapts to the picture: long across a
// plain area, which comes out clean, and short at an edge the signal is strong
// enough to place. What it cannot do is recover detail finer than the signal's
// energy supports, and on a strong signal the discriminator is sharper. So the
// two are blended line by line on the measured SNR, all discriminator above
// softFullDB+softBlendDB and all this below softFullDB.
//
// Because each line waits for the one after it, the picture comes out one line
// late. That is true at every SNR, so that the blend can change without a line
// being repeated or lost.
type softDemod struct {
	n       int // baseband samples per line
	perSamp int // audio samples per baseband sample
	stay    float64
	vert    float64
	fullDB  float64
	blendDB float64
	gamma   float64

	rot  [softStates][]complex128 // e^{-j theta_k i}
	spin []complex128             // scratch

	// Evidence (log-likelihood per sample per state) and the discriminator's
	// output for the last three lines: index 0 is two lines back, 2 the newest.
	ev      [3][]float64
	have    [3]bool
	disc    [3][]uint8
	snrDB   [3]float64
	started int

	sum   []float64 // combined evidence
	alpha []float64
	grey  []float64
	out   []uint8

	snrSmooth float64
}

func newSoftDemod(fs, dev float64, samplesPerLine, decim int, stay, vert, fullDB, blendDB, gamma float64) *softDemod {
	n := (samplesPerLine + decim - 1) / decim
	if gamma <= 0 {
		gamma = 1
	}
	s := &softDemod{
		n: n, perSamp: decim, stay: stay, vert: vert, fullDB: fullDB, blendDB: blendDB, gamma: gamma,
		spin:  make([]complex128, n),
		sum:   make([]float64, n*softStates),
		alpha: make([]float64, n*softStates),
		grey:  make([]float64, n),
		out:   make([]uint8, samplesPerLine),
	}
	fd := fs / float64(decim)
	for k := 0; k < softStates; k++ {
		theta := 2 * math.Pi * (-dev + 2*dev*float64(k)/float64(softStates-1)) / fd
		s.rot[k] = make([]complex128, n)
		for i := range s.rot[k] {
			sn, cs := math.Sincos(-theta * float64(i))
			s.rot[k][i] = complex(cs, sn)
		}
	}
	for i := range s.ev {
		s.ev[i] = make([]float64, n*softStates)
		s.disc[i] = make([]uint8, samplesPerLine)
	}
	return s
}

// lnBesselI0 is the log of the modified Bessel function of order zero, which
// is what the likelihood of a tone of unknown phase in noise comes to.
func lnBesselI0(x float64) float64 {
	if x < 3.75 {
		t := x / 3.75
		t *= t
		return math.Log(1 + t*(3.5156229+t*(3.0899424+t*(1.2067492+t*(0.2659732+t*(0.0360768+t*0.0045813))))))
	}
	return x - 0.5*math.Log(2*math.Pi*x)
}

// weight is how much of the output is this demodulator's at a given SNR.
func (s *softDemod) weight(snrDB float64) float64 {
	w := (s.fullDB + s.blendDB - snrDB) / s.blendDB
	return math.Max(0, math.Min(1, w))
}

// push takes the newest line -- its baseband z, the discriminator's output for
// it, and the meter's reading of it -- and returns the finished line before it,
// one grey level per audio sample. The returned slice is reused by the next
// call.
func (s *softDemod) push(z []complex128, disc []uint8, m *snrMeter) []uint8 {
	// Age the history.
	s.ev[0], s.ev[1], s.ev[2] = s.ev[1], s.ev[2], s.ev[0]
	s.disc[0], s.disc[1], s.disc[2] = s.disc[1], s.disc[2], s.disc[0]
	s.have[0], s.have[1] = s.have[1], s.have[2]
	s.snrDB[0], s.snrDB[1] = s.snrDB[1], s.snrDB[2]
	copy(s.disc[2], disc)

	if len(z) > s.n {
		z = z[:s.n]
	}
	amp, noise, snr := m.amp, m.noise, m.snrDB
	if s.started == 0 {
		s.snrSmooth = snr
	} else {
		s.snrSmooth += 0.5 * (snr - s.snrSmooth)
	}
	s.snrDB[2] = s.snrSmooth

	// Evidence is only worked out while it might be used.
	s.have[2] = len(z) == s.n && s.weight(s.snrSmooth-3) > 0
	if s.have[2] {
		ev := s.ev[2]
		scale := 2 * amp / noise
		for k := 0; k < softStates; k++ {
			rot := s.rot[k]
			for i, v := range z {
				s.spin[i] = v * rot[i]
			}
			var acc complex128
			for i := 0; i < s.n+softLength/2; i++ {
				if i < s.n {
					acc += s.spin[i]
				}
				if i >= softLength {
					acc -= s.spin[i-softLength]
				}
				if c := i - softLength/2; c >= 0 && c < s.n {
					mag := math.Sqrt(real(acc)*real(acc) + imag(acc)*imag(acc))
					ev[c*softStates+k] = lnBesselI0(scale*mag) / softLength
				}
			}
		}
	}

	if s.started < 2 {
		s.started++
	}
	if s.started < 2 {
		copy(s.out, s.disc[2])
		return s.out
	}

	// Finish the middle line.
	w := s.weight(s.snrDB[1])
	if !s.have[1] {
		w = 0
	}
	if w == 0 {
		copy(s.out, s.disc[1])
		return s.out
	}
	copy(s.sum, s.ev[1])
	for _, j := range [2]int{0, 2} {
		if s.have[j] {
			for i, v := range s.ev[j] {
				s.sum[i] += s.vert * v
			}
		}
	}
	gamma := 1 + (s.gamma-1)*math.Max(0, math.Min(1, (s.snrDB[1]-softGammaNoneDB)/(softGammaFullDB-softGammaNoneDB)))
	s.smooth(gamma)

	last := len(s.grey) - 1
	for i := range s.out {
		pos := (float64(i) + 0.5) / float64(s.perSamp)
		j := int(pos)
		if j >= last {
			j = last - 1
		}
		fr := pos - float64(j)
		soft := 255 * (s.grey[j]*(1-fr) + s.grey[j+1]*fr)
		s.out[i] = uint8(w*soft + (1-w)*float64(s.disc[1][i]) + 0.5)
	}
	return s.out
}

// smooth runs the forward-backward algorithm over s.sum and leaves the
// expected grey level of each sample, 0 to 1 and raised to the power gamma, in
// s.grey.
func (s *softDemod) smooth(gamma float64) {
	const K = softStates
	move := (1 - s.stay) / (K - 1)
	keep := s.stay - move

	var prev [K]float64
	for k := range prev {
		prev[k] = 1.0 / K
	}
	for i := 0; i < s.n; i++ {
		ll := s.sum[i*K : i*K+K]
		mx := ll[0]
		for _, v := range ll[1:] {
			if v > mx {
				mx = v
			}
		}
		tot := 0.0
		for _, v := range prev {
			tot += v
		}
		var sum float64
		a := s.alpha[i*K : i*K+K]
		for k := 0; k < K; k++ {
			a[k] = (prev[k]*keep + tot*move) * math.Exp(ll[k]-mx)
			sum += a[k]
		}
		for k := 0; k < K; k++ {
			a[k] /= sum
			prev[k] = a[k]
		}
	}

	var beta [K]float64
	for k := range beta {
		beta[k] = 1
	}
	for i := s.n - 1; i >= 0; i-- {
		a := s.alpha[i*K : i*K+K]
		g, tot := 0.0, 0.0
		for k := 0; k < K; k++ {
			p := a[k] * beta[k]
			g += p * float64(k)
			tot += p
		}
		s.grey[i] = g / tot / (K - 1)
		if gamma != 1 {
			s.grey[i] = math.Pow(s.grey[i], gamma)
		}

		ll := s.sum[i*K : i*K+K]
		mx := ll[0]
		for _, v := range ll[1:] {
			if v > mx {
				mx = v
			}
		}
		var e [K]float64
		et := 0.0
		for k := 0; k < K; k++ {
			e[k] = beta[k] * math.Exp(ll[k]-mx)
			et += e[k]
		}
		sum := 0.0
		for k := 0; k < K; k++ {
			beta[k] = e[k]*keep + et*move
			sum += beta[k]
		}
		for k := range beta {
			beta[k] /= sum
		}
	}
}

// ---------------------------------------------------------------------------
// SNR meter
// ---------------------------------------------------------------------------

// refNoiseHz is the bandwidth SNR is quoted in, the usual HF convention.
const refNoiseHz = 2500.0

// The meter's noise reference: audio bands below anything a fax signal puts
// out, but inside a receiver's SSB passband.
var meterBandsHz = [3]float64{475, 625, 775}

const meterBandQ = 4.0

// meterBlocks is how many slices a line is cut into for the noise reading, and
// meterMedian the median of a slice's power over its mean, for noise in a band
// this wide over a slice this long.
const (
	meterBlocks = 10
	meterMedian = 0.95
)

// biquad is a second-order IIR section, direct form II transposed.
type biquad struct {
	b0, b1, b2, a1, a2 float64
	z1, z2             float64
}

func bandpassBiquad(fs, centre, q float64) biquad {
	w := 2 * math.Pi * centre / fs
	alpha := math.Sin(w) / (2 * q)
	a0 := 1 + alpha
	return biquad{b0: alpha / a0, b2: -alpha / a0, a1: -2 * math.Cos(w) / a0, a2: (1 - alpha) / a0}
}

func (b *biquad) step(x float64) float64 {
	y := b.b0*x + b.z1
	b.z1 = b.b1*x - b.a1*y + b.z2
	b.z2 = b.b2*x - b.a2*y
	return y
}

// snrMeter measures the signal-to-noise ratio of each line.
//
// It has to work on a real picture, and the textbook way of telling a
// constant-envelope signal from noise (the moments of the envelope) does not:
// a chart's fine detail, band-limited, has an envelope busy enough to read as
// 8 dB on a signal the server reports at 35. So the noise is measured where
// there is nothing else: three narrow bands of audio between 400 and 850 Hz,
// below the lowest sideband a fax signal has. The quietest of the three is
// taken, so that an interfering carrier in one of them does not pass for
// noise, and within each band the median of the line's meterBlocks slices, so
// that a static crash does not either: a crash is over in milliseconds, and
// the picture either side of it is as good as it was. Signal power is what the
// demodulator's own filter passes, less the noise that filter lets through.
//
// Against recordings it reads within a decibel of the server's own figure
// (15.7 dB for a GYA chart the server reported at 15.7), and with noise added
// to a strong recording it follows the true SNR to within a decibel or so
// down to -3 dB, reading a couple of decibels high below that.
type snrMeter struct {
	bands   [3][2]biquad
	enbw    [3]float64 // noise bandwidth of each band's filter, Hz
	block   [3][meterBlocks]float64
	preENBW float64 // of the demodulator's filter, two-sided, Hz

	amp   float64 // signal amplitude in the baseband
	noise float64 // noise power per baseband sample
	snrDB float64 // in refNoiseHz
}

func newSNRMeter(fs float64, w *weightedDemod) *snrMeter {
	m := &snrMeter{}
	for i, f := range meterBandsHz {
		m.bands[i] = [2]biquad{bandpassBiquad(fs, f, meterBandQ), bandpassBiquad(fs, f, meterBandQ)}
		// Integrate the cascade's power response numerically.
		const steps = 4096
		for k := 0; k < steps; k++ {
			wk := math.Pi * (float64(k) + 0.5) / steps
			b := m.bands[i][0]
			num := complex(b.b0, 0) + complex(b.b2, 0)*cmplx.Rect(1, -2*wk)
			den := 1 + complex(b.a1, 0)*cmplx.Rect(1, -wk) + complex(b.a2, 0)*cmplx.Rect(1, -2*wk)
			h := cmplx.Abs(num / den)
			m.enbw[i] += h * h * h * h * (fs / 2) / steps
		}
	}
	for _, t := range w.taps {
		m.preENBW += t * t
	}
	m.preENBW *= fs
	return m
}

// line takes one line of audio and its baseband and updates the reading.
func (m *snrMeter) line(samples []int16, z []complex128) {
	per := len(samples) / meterBlocks
	for i := range m.block {
		m.block[i] = [meterBlocks]float64{}
	}
	for j, s := range samples[:per*meterBlocks] {
		x := float64(s) / 32768.0
		for i := range m.bands {
			y := m.bands[i][1].step(m.bands[i][0].step(x))
			m.block[i][j/per] += y * y
		}
	}
	n0 := math.Inf(1) // noise power per Hz of audio
	for i := range m.block {
		b := m.block[i][:]
		sort.Float64s(b)
		median := (b[meterBlocks/2-1] + b[meterBlocks/2]) / 2
		if d := median / meterMedian / float64(per) / m.enbw[i]; d < n0 {
			n0 = d
		}
	}
	var p float64
	for _, v := range z {
		p += real(v)*real(v) + imag(v)*imag(v)
	}
	p /= float64(len(z))

	// A real signal of power S appears in the baseband with power S/2, and
	// noise of density n0 with power n0*preENBW/2.
	m.noise = math.Max(n0*m.preENBW/2, 1e-12)
	half := math.Max(p-m.noise, 0.01*m.noise)
	m.amp = math.Sqrt(half)
	m.snrDB = 10 * math.Log10(2*half/(n0*refNoiseHz+1e-30))
}

package main

// sensitivity_test.go — offline sensitivity harness for the fax decoder.
//
// It feeds the decoder synthetic broadcasts (faxsim_test.go) through a
// controlled channel and scores what comes out against the known chart, for
// each decoder variant in variants(). The same audio goes to every variant, so
// the comparison is paired.
//
// Three questions, three sweeps:
//
//	TestSweepImage      how faithful is the picture, given perfect sync?
//	TestSweepSync       is the broadcast found, phased and kept to its end?
//	TestSweepFalseAlarm does anything start a picture when nothing was sent?
//
// The sweeps take minutes, so they only run when asked for:
//
//	WEFAX_SWEEP=1 go test -run 'TestSweep' -v -timeout 60m .
//
//	WEFAX_TRIALS=n      trials per condition (default 12)
//	WEFAX_OUT=dir       also write results as CSV and the decoded pictures as PNG
//	WEFAX_VARIANTS=a,b  only these variants (default all)
//
// A recording can be compared the same way, optionally with noise added:
//
//	WEFAX_WAV=rec.wav WEFAX_OUT=dir [WEFAX_WAV_NOISE_DB=-6] go test -run TestWAVCompare -v .
//
// TestSimSanity always runs. It is quick, and it is what says the harness
// itself still measures something: a clean broadcast must decode cleanly.

import (
	"encoding/binary"
	"encoding/csv"
	"fmt"
	"image"
	"image/png"
	"io"
	"log"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const simRate = 12000 // what UberSDR delivers for USB

// variant is one decoder configuration under test.
type variant struct {
	name string
	cfg  WEFAXConfig
}

// variants lists the decoders compared by every sweep. "legacy" is the
// original decoder, the baseline the others are judged against; "default" is
// what the program runs. The rest are steps between the two: other filter
// widths, the tone detector alone, and "hard", which is the default without
// its weak-signal demodulator.
func variants() []variant {
	mk := func(pre, smooth float64, tones bool) WEFAXConfig {
		c := DefaultWEFAXConfig()
		c.PreFilterHz, c.VideoSmoothPx, c.RobustTones, c.AudioTones, c.AveragedPhasing = pre, smooth, tones, false, false
		c.SoftDemod = false
		return c
	}
	hard := DefaultWEFAXConfig()
	hard.SoftDemod = false
	all := []variant{
		{"legacy", mk(0, 0, false)},
		{"smooth", mk(0, 1, false)},
		{"pre1000", mk(1000, 0, false)},
		{"pre800", mk(800, 0, false)},
		{"pre600", mk(600, 0, false)},
		{"tones", mk(0, 0, true)},
		{"pre800+tones", mk(800, 0, true)},
		{"hard", hard},
		{"default", DefaultWEFAXConfig()},
	}
	want := os.Getenv("WEFAX_VARIANTS")
	if want == "" {
		return all
	}
	var picked []variant
	for _, name := range strings.Split(want, ",") {
		for _, v := range all {
			if v.name == strings.TrimSpace(name) {
				picked = append(picked, v)
			}
		}
	}
	return picked
}

func quietLogs(t *testing.T) {
	t.Helper()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
}

func quietBench(b *testing.B) {
	b.Helper()
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(os.Stderr) })
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// ---------------------------------------------------------------------------
// Running the decoder
// ---------------------------------------------------------------------------

type simEvent struct {
	kind byte // MsgStart or MsgStop
	at   int  // audio sample by which the decoder had reported it
}

type decodeRun struct {
	rows   [][]uint8
	lineNo []int // the decoder's own line number for each row
	rowAt  []int // audio sample by which each row had been emitted
	events []simEvent
}

// runDecoder drives a decoder synchronously over pcm, in packets the size the
// server sends, and collects everything it reports.
func runDecoder(cfg WEFAXConfig, fs int, pcm []int16) *decodeRun {
	d := NewWEFAXDecoder(fs, cfg)
	out := make(chan []byte, 256)
	run := &decodeRun{}
	const packet = 240
	for off := 0; off < len(pcm); off += packet {
		end := off + packet
		if end > len(pcm) {
			end = len(pcm)
		}
		d.processSamples(pcm[off:end], out)
		for len(out) > 0 {
			msg := <-out
			switch msg[0] {
			case MsgStart, MsgStop:
				run.events = append(run.events, simEvent{msg[0], end})
			case MsgImageLine:
				run.lineNo = append(run.lineNo, int(binary.BigEndian.Uint32(msg[1:5])))
				run.rows = append(run.rows, msg[9:])
				run.rowAt = append(run.rowAt, end)
			}
		}
	}
	return run
}

// freeDecode decodes free-running and numbers the rows by the line of audio
// each came from. The weak-signal demodulator delivers every line one line
// late, which would otherwise be scored as the wrong picture.
func freeDecode(cfg WEFAXConfig, fs int, pcm []int16) *decodeRun {
	run := runDecoder(freeRun(cfg), fs, pcm)
	if cfg.SoftDemod && cfg.PreFilterHz > 0 {
		for i := range run.lineNo {
			run.lineNo[i]--
		}
	}
	return run
}

// freeRun turns off everything but the demodulator: every line of audio
// becomes a line of picture, so a broadcast that starts on a line boundary
// comes out aligned with its chart and fidelity can be scored on its own.
func freeRun(cfg WEFAXConfig) WEFAXConfig {
	cfg.UsePhasing = false
	cfg.AutoStart = false
	cfg.AutoStop = false
	return cfg
}

// ---------------------------------------------------------------------------
// Scoring
// ---------------------------------------------------------------------------

type imageScore struct {
	corr float64 // Pearson correlation with the chart; blind to gain and offset
	rmse float64 // in grey levels
	ber  float64 // fraction of line-art pixels on the wrong side of mid-grey
	lost float64 // fraction of the line art's black pixels that came out white
}

// scoreImage compares a free-run decode with the chart. shift is how many
// pixels the decoder's filters delay the picture (see calibrateShift).
func scoreImage(run *decodeRun, chart [][]uint8, lineArt [][]bool, shift int) imageScore {
	const skipLines, margin = 4, 24
	var n, sx, sy, sxx, syy, sxy, se float64
	var bits, wrong, black, lost float64
	for i, row := range run.rows {
		y := run.lineNo[i]
		if y < skipLines || y >= len(chart) {
			continue
		}
		for x := margin; x < len(row)-margin; x++ {
			got, want := float64(row[x]), float64(chart[y][x-shift])
			n++
			sx += got
			sy += want
			sxx += got * got
			syy += want * want
			sxy += got * want
			se += (got - want) * (got - want)
			if lineArt[y][x-shift] {
				bits++
				if (got >= 128) != (want >= 128) {
					wrong++
				}
				if want < 64 {
					black++
					if got >= 128 {
						lost++
					}
				}
			}
		}
	}
	if n == 0 || bits == 0 {
		return imageScore{rmse: 255, ber: 0.5}
	}
	cov := sxy - sx*sy/n
	den := math.Sqrt((sxx - sx*sx/n) * (syy - sy*sy/n))
	s := imageScore{rmse: math.Sqrt(se / n), ber: wrong / bits}
	if black > 0 {
		s.lost = lost / black
	}
	if den > 0 {
		s.corr = cov / den
	}
	return s
}

// calibrateShift finds a variant's horizontal delay from a noiseless decode.
// On air the phasing lines pass through the same filters and absorb it; in
// free-run nothing does, and a couple of pixels of delay would otherwise be
// scored as error.
func calibrateShift(cfg WEFAXConfig, sim *faxSim) int {
	chart, lineArt := testChart(sim.width, 24)
	tx := sim.build(chart, txOpts{})
	pcm := chanCfg{snrDB: 60}.apply(tx, sim.fs, rand.New(rand.NewSource(1)))
	run := freeDecode(cfg, sim.fs, pcm)
	best, bestRMSE := 0, math.Inf(1)
	for s := -20; s <= 20; s++ {
		if r := scoreImage(run, chart, lineArt, s).rmse; r < bestRMSE {
			best, bestRMSE = s, r
		}
	}
	return best
}

// columnProfile is the mean of each column over a set of rows.
func columnProfile(rows [][]uint8, width int) []float64 {
	p := make([]float64, width)
	if len(rows) == 0 {
		return p
	}
	for _, r := range rows {
		for x := 0; x < width; x++ {
			p[x] += float64(r[x])
		}
	}
	mean := 0.0
	for x := range p {
		p[x] /= float64(len(rows))
		mean += p[x]
	}
	mean /= float64(width)
	for x := range p {
		p[x] -= mean
	}
	return p
}

// profileShift returns the circular shift that best lines got up with want.
// Averaging down the columns makes this far more robust than the picture
// itself, so it still reads the phasing when the picture is mostly noise.
func profileShift(got, want []float64) int {
	w := len(want)
	best, bestV := 0, math.Inf(-1)
	for s := 0; s < w; s++ {
		v := 0.0
		for x := 0; x < w; x++ {
			v += want[x] * got[(x+s)%w]
		}
		if v > bestV {
			best, bestV = s, v
		}
	}
	if best > w/2 {
		best -= w
	}
	return best
}

type syncScore struct {
	started   bool // START reported during the tone (or just after)
	phased    bool // and the picture is within 2% of its true horizontal position
	complete  bool // and at least 90% of the chart's lines came out
	stopped   bool // STOP reported during the tone (or just after)
	falseStop bool // STOP reported while the chart was still being sent
}

// scoreSync judges a decode of a full broadcast.
func scoreSync(run *decodeRun, tx *transmission, sim *faxSim, wantProfile []float64, refShift int) syncScore {
	var s syncScore
	grace := 4 * sim.fs
	imageEnd := tx.imageBeg + tx.imageLines*sim.spl
	for _, e := range run.events {
		switch e.kind {
		case MsgStart:
			if e.at >= tx.startBeg && e.at <= tx.startEnd+grace {
				s.started = true
			}
		case MsgStop:
			if e.at >= tx.stopBeg && e.at <= tx.stopEnd+grace {
				s.stopped = true
			} else if e.at > tx.imageBeg && e.at < tx.stopBeg {
				s.falseStop = true
			}
		}
	}
	if !s.started {
		return s
	}
	var rows [][]uint8
	for i, at := range run.rowAt {
		if at > tx.imageBeg+sim.spl && at <= imageEnd+sim.spl {
			rows = append(rows, run.rows[i])
		}
	}
	if len(rows) < tx.imageLines/4 {
		return s
	}
	err := profileShift(columnProfile(rows, sim.width), wantProfile) - refShift
	s.phased = err >= -sim.width/50 && err <= sim.width/50
	s.complete = s.phased && !s.falseStop && len(rows) >= tx.imageLines*9/10
	return s
}

// ---------------------------------------------------------------------------
// Conditions
// ---------------------------------------------------------------------------

func snrLabel(db float64) string { return fmt.Sprintf("%+.0f dB", db) }

// sweepConditions is the set of channels every sweep visits. SNR is in a
// 2.5 kHz bandwidth; for the fading channels it is the average.
func sweepConditions() []chanCfg {
	var cs []chanCfg
	for _, snr := range []float64{20, 12, 9, 6, 3, 0, -3, -6} {
		cs = append(cs, chanCfg{name: "awgn " + snrLabel(snr), snrDB: snr})
	}
	for _, snr := range []float64{20, 12, 6, 0} {
		cs = append(cs, chanCfg{name: "flat fade 0.5Hz " + snrLabel(snr), snrDB: snr,
			fade: fadeFlat, dopplerHz: 0.5})
	}
	for _, snr := range []float64{20, 12, 6, 0} {
		cs = append(cs, chanCfg{name: "2-path 1ms 0.5Hz " + snrLabel(snr), snrDB: snr,
			fade: fadeTwoPath, dopplerHz: 0.5, delayMs: 1})
	}
	for _, snr := range []float64{20, 12, 6} {
		cs = append(cs, chanCfg{name: "2-path 2ms 1Hz " + snrLabel(snr), snrDB: snr,
			fade: fadeTwoPath, dopplerHz: 1, delayMs: 2})
	}
	for _, snr := range []float64{12, 6} {
		cs = append(cs, chanCfg{name: "static crashes " + snrLabel(snr), snrDB: snr,
			impulsesPerSec: 5, impulseDB: 20})
	}
	for _, snr := range []float64{12, 6} {
		cs = append(cs, chanCfg{name: "carrier 2100Hz -6dB " + snrLabel(snr), snrDB: snr,
			toneHz: 2100, toneDB: -6})
	}
	for _, off := range []float64{30, -30} {
		cs = append(cs, chanCfg{name: fmt.Sprintf("mistuned %+.0fHz +6 dB", off), snrDB: 6, offsetHz: off})
	}
	return cs
}

// ---------------------------------------------------------------------------
// Sweep machinery
// ---------------------------------------------------------------------------

// forEachTrial calls fn for every (condition, trial) on all CPUs. fn gets a
// generator seeded from the pair, so a rerun reproduces the same audio.
func forEachTrial(conds, trials int, fn func(cond, trial int, rng *rand.Rand)) {
	type job struct{ c, t int }
	jobs := make(chan job)
	var wg sync.WaitGroup
	for w := 0; w < runtime.NumCPU(); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				fn(j.c, j.t, rand.New(rand.NewSource(int64(j.c)*1000003+int64(j.t)*7919+1)))
			}
		}()
	}
	for c := 0; c < conds; c++ {
		for t := 0; t < trials; t++ {
			jobs <- job{c, t}
		}
	}
	close(jobs)
	wg.Wait()
}

type table struct {
	header []string
	rows   [][]string
}

func (tb *table) String() string {
	width := make([]int, len(tb.header))
	for i, h := range tb.header {
		width[i] = len(h)
	}
	for _, r := range tb.rows {
		for i, c := range r {
			if len(c) > width[i] {
				width[i] = len(c)
			}
		}
	}
	var sb strings.Builder
	line := func(cells []string) {
		for i, c := range cells {
			if i == 0 {
				fmt.Fprintf(&sb, "%-*s", width[i], c)
			} else {
				fmt.Fprintf(&sb, "  %*s", width[i], c)
			}
		}
		sb.WriteByte('\n')
	}
	line(tb.header)
	for _, r := range tb.rows {
		line(r)
	}
	return sb.String()
}

// metricTable lays one measurement out with a row per condition and a column
// per variant.
func metricTable(conds []string, vs []variant, cell func(c, v int) string) *table {
	tb := &table{header: []string{"condition"}}
	for _, v := range vs {
		tb.header = append(tb.header, v.name)
	}
	for c, name := range conds {
		row := []string{name}
		for v := range vs {
			row = append(row, cell(c, v))
		}
		tb.rows = append(tb.rows, row)
	}
	return tb
}

func (tb *table) writeCSV(t *testing.T, name string) {
	dir := os.Getenv("WEFAX_OUT")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := csv.NewWriter(f)
	if err := w.WriteAll(append([][]string{tb.header}, tb.rows...)); err != nil {
		t.Fatal(err)
	}
}

func writePNG(t *testing.T, name string, rows [][]uint8) {
	dir := os.Getenv("WEFAX_OUT")
	if dir == "" || len(rows) == 0 {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	img := image.NewGray(image.Rect(0, 0, len(rows[0]), len(rows)))
	for y, r := range rows {
		copy(img.Pix[y*img.Stride:], r)
	}
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

func fileSafe(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.':
			return r
		case r == '+':
			return 'p'
		}
		return '_'
	}, s)
}

func requireSweep(t *testing.T) {
	t.Helper()
	if os.Getenv("WEFAX_SWEEP") == "" {
		t.Skip("set WEFAX_SWEEP=1 to run the sensitivity sweeps")
	}
	quietLogs(t)
}

// ---------------------------------------------------------------------------
// Always-on sanity check
// ---------------------------------------------------------------------------

// TestSimSanity is the harness and every variant checking each other: a
// strong, clean broadcast has to be found, phased, decoded faithfully and
// stopped, and noise on its own has to produce nothing. If this fails for the
// baseline, no number from the sweeps means anything; if it fails for another
// variant, that variant is broken rather than merely less sensitive.
func TestSimSanity(t *testing.T) {
	quietLogs(t)
	sim := newFaxSim(simRate)
	clean := chanCfg{snrDB: 30}
	chart, lineArt := testChart(sim.width, 60)

	picture := clean.apply(sim.build(chart, txOpts{}), sim.fs, rand.New(rand.NewSource(2)))
	tx := sim.build(chart, fullBroadcast)
	broadcast := clean.apply(tx, sim.fs, rand.New(rand.NewSource(3)))
	noise := chanCfg{noSignal: true}.apply(tx, sim.fs, rand.New(rand.NewSource(4)))

	for _, v := range variants() {
		shift := calibrateShift(v.cfg, sim)

		img := scoreImage(freeDecode(v.cfg, sim.fs, picture), chart, lineArt, shift)
		t.Logf("%-13s clean picture: delay %d px, corr %.3f, rmse %.1f, ber %.2f%%", v.name, shift, img.corr, img.rmse, 100*img.ber)
		if img.corr < 0.85 || img.ber > 0.08 {
			t.Errorf("%s: clean picture decoded badly: %+v", v.name, img)
		}

		got := scoreSync(runDecoder(v.cfg, sim.fs, broadcast), tx, sim, columnProfile(chart, sim.width), shift)
		if !got.started || !got.phased || !got.complete || !got.stopped || got.falseStop {
			t.Errorf("%s: clean broadcast not received whole: %+v", v.name, got)
		}

		if run := runDecoder(v.cfg, sim.fs, noise); len(run.events) != 0 || len(run.rows) != 0 {
			t.Errorf("%s: noise alone produced %d events and %d rows", v.name, len(run.events), len(run.rows))
		}
	}
}

// ---------------------------------------------------------------------------
// Sweeps
// ---------------------------------------------------------------------------

// The three sweeps, each returning one result per condition and variant. The
// tests below print them; the regression gate in regression_test.go compares
// them with the recorded baseline.

// imageSweep measures picture fidelity with perfect sync. Scores are sums over
// the trials.
func imageSweep(t *testing.T, vs []variant, trials int) (names []string, sum [][]imageScore) {
	sim := newFaxSim(simRate)
	conds := sweepConditions()
	chart, lineArt := testChart(sim.width, 80)
	tx := sim.build(chart, txOpts{})
	writePNG(t, "chart.png", chart)

	shifts := make([]int, len(vs))
	for i, v := range vs {
		shifts[i] = calibrateShift(v.cfg, sim)
	}
	sum = make([][]imageScore, len(conds))
	for i := range sum {
		sum[i] = make([]imageScore, len(vs))
		names = append(names, conds[i].name)
	}
	var mu sync.Mutex
	forEachTrial(len(conds), trials, func(c, trial int, rng *rand.Rand) {
		pcm := conds[c].apply(tx, sim.fs, rng)
		for i, v := range vs {
			run := freeDecode(v.cfg, sim.fs, pcm)
			s := scoreImage(run, chart, lineArt, shifts[i])
			mu.Lock()
			sum[c][i].corr += s.corr
			sum[c][i].rmse += s.rmse
			sum[c][i].ber += s.ber
			sum[c][i].lost += s.lost
			if trial == 0 {
				writePNG(t, fmt.Sprintf("image_%02d_%s_%s.png", c, fileSafe(conds[c].name), fileSafe(v.name)), run.rows)
			}
			mu.Unlock()
		}
	})
	return names, sum
}

type syncTally struct{ started, phased, complete, stopped, falseStop int }

// syncSweep counts how many full broadcasts are found, phased, kept whole and
// stopped.
func syncSweep(vs []variant, trials int) (names []string, sum [][]syncTally) {
	sim := newFaxSim(simRate)
	conds := sweepConditions()
	chart, _ := testChart(sim.width, 100)
	tx := sim.build(chart, fullBroadcast)
	want := columnProfile(chart, sim.width)

	shifts := make([]int, len(vs))
	for i, v := range vs {
		shifts[i] = calibrateShift(v.cfg, sim)
	}
	sum = make([][]syncTally, len(conds))
	for i := range sum {
		sum[i] = make([]syncTally, len(vs))
		names = append(names, conds[i].name)
	}
	var mu sync.Mutex
	forEachTrial(len(conds), trials, func(c, trial int, rng *rand.Rand) {
		pcm := conds[c].apply(tx, sim.fs, rng)
		for i, v := range vs {
			s := scoreSync(runDecoder(v.cfg, sim.fs, pcm), tx, sim, want, shifts[i])
			mu.Lock()
			for _, f := range []struct {
				hit bool
				n   *int
			}{{s.started, &sum[c][i].started}, {s.phased, &sum[c][i].phased}, {s.complete, &sum[c][i].complete},
				{s.stopped, &sum[c][i].stopped}, {s.falseStop, &sum[c][i].falseStop}} {
				if f.hit {
					*f.n++
				}
			}
			mu.Unlock()
		}
	})
	return names, sum
}

type alarmTally struct{ starts, stops int }

// episodes counts START and STOP reports, taking a run of repeats as one: STOP
// is repeated on every line while its tone lasts.
func episodes(run *decodeRun, fs int) (starts, stops int) {
	last := map[byte]int{}
	for _, e := range run.events {
		if prev, seen := last[e.kind]; !seen || e.at-prev > 5*fs {
			if e.kind == MsgStart {
				starts++
			} else {
				stops++
			}
		}
		last[e.kind] = e.at
	}
	return starts, stops
}

// falseAlarmSweep counts START and STOP reports in audio that has neither
// tone: ten minutes per trial of each condition. The chart conditions are a
// broadcast joined after its START, in which nothing should start a picture.
func falseAlarmSweep(vs []variant, trials int) (names []string, sum [][]alarmTally) {
	sim := newFaxSim(simRate)
	chart, _ := testChart(sim.width, 1200)
	silence := &transmission{sig: make([]complex128, 600*sim.fs)}
	picture := sim.build(chart, txOpts{})
	conds := []struct {
		cfg chanCfg
		tx  *transmission
	}{
		{chanCfg{name: "noise only", noSignal: true}, silence},
		{chanCfg{name: "noise + carrier 1900Hz", noSignal: true, toneHz: 1900, toneDB: 0}, silence},
		{chanCfg{name: "noise + static crashes", noSignal: true, impulsesPerSec: 5, impulseDB: 20}, silence},
		{chanCfg{name: "picture, no START, +20 dB", snrDB: 20}, picture},
		{chanCfg{name: "picture, no START, +3 dB", snrDB: 3}, picture},
		{chanCfg{name: "picture, no START, 2-path +12 dB", snrDB: 12, fade: fadeTwoPath, dopplerHz: 1, delayMs: 2}, picture},
	}
	sum = make([][]alarmTally, len(conds))
	for i := range sum {
		sum[i] = make([]alarmTally, len(vs))
		names = append(names, conds[i].cfg.name)
	}
	var mu sync.Mutex
	forEachTrial(len(conds), trials, func(c, trial int, rng *rand.Rand) {
		pcm := conds[c].cfg.apply(conds[c].tx, sim.fs, rng)
		for i, v := range vs {
			starts, stops := episodes(runDecoder(v.cfg, sim.fs, pcm), sim.fs)
			mu.Lock()
			sum[c][i].starts += starts
			sum[c][i].stops += stops
			mu.Unlock()
		}
	})
	return names, sum
}

func TestSweepImage(t *testing.T) {
	requireSweep(t)
	vs := variants()
	trials := envInt("WEFAX_TRIALS", 12)
	names, sum := imageSweep(t, vs, trials)

	n := float64(trials)
	corr := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%.3f", sum[c][v].corr/n) })
	rmse := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%.1f", sum[c][v].rmse/n) })
	ber := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%.2f", 100*sum[c][v].ber/n) })
	lost := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%.1f", 100*sum[c][v].lost/n) })
	t.Logf("picture fidelity with perfect sync, mean of %d trials per condition\n\n"+
		"correlation with the chart (1 = perfect)\n%s\n"+
		"line-art pixels on the wrong side of mid-grey, %%\n%s\n"+
		"black line-art pixels that came out white, %%\n%s", trials, corr, ber, lost)
	lost.writeCSV(t, "image_lost.csv")
	corr.writeCSV(t, "image_corr.csv")
	rmse.writeCSV(t, "image_rmse.csv")
	ber.writeCSV(t, "image_ber.csv")
}

func TestSweepSync(t *testing.T) {
	requireSweep(t)
	vs := variants()
	trials := envInt("WEFAX_TRIALS", 12)
	names, sum := syncSweep(vs, trials)

	count := func(pick func(syncTally) int) *table {
		return metricTable(names, vs, func(c, v int) string { return strconv.Itoa(pick(sum[c][v])) })
	}
	started := count(func(s syncTally) int { return s.started })
	phased := count(func(s syncTally) int { return s.phased })
	whole := count(func(s syncTally) int { return s.complete })
	stopped := count(func(s syncTally) int { return s.stopped })
	cut := count(func(s syncTally) int { return s.falseStop })
	t.Logf("full broadcasts, out of %d per condition\n\n"+
		"START found\n%s\n"+
		"received whole: START found, picture horizontally aligned, at least 90%% of its lines kept, no false STOP\n%s\n"+
		"STOP found\n%s\n"+
		"STOP falsely reported mid-picture\n%s", trials, started, whole, stopped, cut)
	started.writeCSV(t, "sync_start.csv")
	phased.writeCSV(t, "sync_phased.csv")
	whole.writeCSV(t, "sync_whole.csv")
	stopped.writeCSV(t, "sync_stop.csv")
	cut.writeCSV(t, "sync_false_stop.csv")
}

func TestSweepFalseAlarm(t *testing.T) {
	requireSweep(t)
	vs := variants()
	trials := envInt("WEFAX_TRIALS", 12)
	names, sum := falseAlarmSweep(vs, trials)

	tb := metricTable(names, vs, func(c, v int) string {
		return fmt.Sprintf("%d / %d", sum[c][v].starts, sum[c][v].stops)
	})
	t.Logf("false START / STOP detections in %.1f hours of audio per condition (none of it contains either tone)\n\n%s",
		float64(trials)/6, tb)
	tb.writeCSV(t, "false_alarm.csv")
}

// ---------------------------------------------------------------------------
// Recordings
// ---------------------------------------------------------------------------

// readWAV returns the first channel of a 16-bit PCM WAV file.
func readWAV(path string) (pcm []int16, rate int, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	if len(raw) < 12 || string(raw[:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, 0, fmt.Errorf("%s: not a WAV file", path)
	}
	channels := 0
	for off := 12; off+8 <= len(raw); {
		id := string(raw[off : off+4])
		size := int(binary.LittleEndian.Uint32(raw[off+4:]))
		body := raw[off+8:]
		if size > len(body) {
			size = len(body) // streamed recordings leave the length unset
		}
		body = body[:size]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, 0, fmt.Errorf("%s: short fmt chunk", path)
			}
			if f := binary.LittleEndian.Uint16(body); f != 1 && f != 0xFFFE {
				return nil, 0, fmt.Errorf("%s: not PCM (format %d)", path, f)
			}
			channels = int(binary.LittleEndian.Uint16(body[2:]))
			rate = int(binary.LittleEndian.Uint32(body[4:]))
			if bits := binary.LittleEndian.Uint16(body[14:]); bits != 16 {
				return nil, 0, fmt.Errorf("%s: %d-bit samples, want 16", path, bits)
			}
		case "data":
			if channels == 0 {
				return nil, 0, fmt.Errorf("%s: data before fmt", path)
			}
			for i := 0; i+2*channels <= len(body); i += 2 * channels {
				pcm = append(pcm, int16(binary.LittleEndian.Uint16(body[i:])))
			}
			return pcm, rate, nil
		}
		off += 8 + size + size%2
	}
	return nil, 0, fmt.Errorf("%s: no data chunk", path)
}

// TestWAVCompare decodes a recording with every variant and writes the
// pictures side by side. WEFAX_WAV_NOISE_DB adds white noise at that level
// relative to the recording's own power, to push a good recording down toward
// the point where the variants differ.
func TestWAVCompare(t *testing.T) {
	path := os.Getenv("WEFAX_WAV")
	if path == "" {
		t.Skip("set WEFAX_WAV to a 16-bit PCM recording")
	}
	if os.Getenv("WEFAX_OUT") == "" {
		t.Fatal("set WEFAX_OUT to the directory the pictures should go in")
	}
	quietLogs(t)
	pcm, rate, err := readWAV(path)
	if err != nil {
		t.Fatal(err)
	}
	if v := os.Getenv("WEFAX_WAV_NOISE_DB"); v != "" {
		db, err := strconv.ParseFloat(v, 64)
		if err != nil {
			t.Fatalf("WEFAX_WAV_NOISE_DB: %v", err)
		}
		power := 0.0
		for _, s := range pcm {
			power += float64(s) * float64(s)
		}
		sigma := math.Sqrt(power/float64(len(pcm))) * math.Pow(10, db/20)
		rng := rand.New(rand.NewSource(1))
		for i, s := range pcm {
			x := float64(s) + sigma*rng.NormFloat64()
			pcm[i] = int16(math.Max(-32768, math.Min(32767, x)))
		}
	}
	base := fileSafe(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	for _, v := range variants() {
		run := runDecoder(v.cfg, rate, pcm)
		// Split the rows into pictures wherever the decoder restarted its count.
		pictures, first := 0, 0
		for i := 1; i <= len(run.rows); i++ {
			if i == len(run.rows) || run.lineNo[i] < run.lineNo[i-1] {
				pictures++
				writePNG(t, fmt.Sprintf("%s_%s_%d.png", base, fileSafe(v.name), pictures), run.rows[first:i])
				first = i
			}
		}
		starts, stops := 0, 0
		for _, e := range run.events {
			if e.kind == MsgStart {
				starts++
			} else {
				stops++
			}
		}
		t.Logf("%-12s %d START, %d STOP messages, %d rows in %d picture(s)", v.name, starts, stops, len(run.rows), pictures)
	}
}

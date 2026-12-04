package main

// wavnoise_test.go — a real broadcast pushed down into noise.
//
// The synthetic sweeps know the chart exactly but only resemble a broadcast.
// This goes the other way: it takes a recording of a strong broadcast, treats
// what the original decoder makes of it as the truth, then adds noise in
// measured amounts and asks each variant for the picture again.
//
//	WEFAX_WAV=rec.wav [WEFAX_OUT=dir] [WEFAX_TRIALS=n] go test -run TestWAVNoise -v -timeout 60m .
//
// The recording must hold a complete broadcast, START to STOP, at an SNR high
// enough (30 dB or so) that its own noise does not matter. SNR figures are for
// the added noise against the recording's own power, in refNoiseBW; the noise
// is passed through the same receive filter as in the synthetic channel.
//
// Using the original decoder's clean picture as the reference tilts the
// fidelity figures in its favour: it is sharper than a decoder with a narrower
// filter, and that sharpness is scored as truth. A variant that still does
// better has done so against the grain.

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"sync"
	"testing"
)

// addNoise returns pcm plus band-limited Gaussian noise at the given SNR
// relative to signalPower, scaled as a whole to stay inside int16.
func addNoise(pcm []int16, fs int, signalPower, snrDB float64, rng *rand.Rand) []int16 {
	sigma := math.Sqrt(signalPower / math.Pow(10, snrDB/10) * (float64(fs) / 2) / refNoiseBW)
	h := designBandpass(fs, 300, 2800, 127)
	ring := make([]float64, len(h))
	pos := 0

	// The decoder does not care about level, so make room for the noise
	// rather than clip it.
	total := math.Sqrt(signalPower + sigma*sigma*refNoiseBW/(float64(fs)/2))
	gain := math.Min(1, 32767/(4.5*total))

	out := make([]int16, len(pcm))
	for i, s := range pcm {
		ring[pos] = sigma * rng.NormFloat64()
		pos++
		if pos == len(ring) {
			pos = 0
		}
		acc := 0.0
		idx := pos
		for _, hk := range h {
			acc += hk * ring[idx]
			idx++
			if idx == len(ring) {
				idx = 0
			}
		}
		v := gain * (float64(s) + acc)
		out[i] = int16(math.Max(-32768, math.Min(32767, v)))
	}
	return out
}

// wavNoiseSNRs are the levels the recording is pushed down to.
var wavNoiseSNRs = []float64{20, 12, 9, 6, 3, 0, -3, -6, -9, -12}

type wavNoiseTally struct {
	img              imageScore // sums over the trials
	started, stopped int
	aligned          int     // picture within 2% of where the clean decode puts it
	rows             float64 // sum over the trials
}

type wavNoiseResult struct {
	seconds, lines int
	cleanRows      []int             // per variant, without added noise
	sum            [][]wavNoiseTally // per SNR, per variant
}

// wavNoise runs the experiment on the first complete broadcast in pcm. dump,
// if not nil, receives the first trial's pictures.
func wavNoise(pcm []int16, rate int, vs []variant, trials int, dump func(name string, rows [][]uint8)) (*wavNoiseResult, error) {
	all := pcm
	sim := newFaxSim(rate)
	legacy := DefaultWEFAXConfig()
	legacy.PreFilterHz, legacy.VideoSmoothPx, legacy.RobustTones, legacy.AudioTones, legacy.AveragedPhasing = 0, 0, false, false, false

	// Find the first complete broadcast with the default decoder.
	clean := runDecoder(DefaultWEFAXConfig(), rate, all)
	start, stop := -1, -1
	for _, e := range clean.events {
		if e.kind == MsgStart && start < 0 {
			start = e.at
		}
		if e.kind == MsgStop && start >= 0 && e.at-start > 120*rate {
			stop = e.at
			break
		}
	}
	if stop < 0 {
		return nil, fmt.Errorf("no complete broadcast (START then STOP) in the recording")
	}
	lead := 20 * rate
	if start < lead {
		lead = start
	}
	from, to := start-lead, stop+15*rate
	if to > len(all) {
		to = len(all)
	}
	seg := all[from:to]
	start, stop = start-from, stop-from

	power := 0.0
	for _, s := range seg[start:stop] {
		power += float64(s) * float64(s)
	}
	power /= float64(stop - start)

	// The reference picture: the original decoder, free-running, on the clean
	// recording. Free-running, every variant cuts the audio into the same
	// lines whatever the noise does to its sync, so pictures line up row for
	// row. Only the body of the picture is scored, clear of the phasing lines
	// and the STOP tone.
	ref := freeDecode(legacy, rate, seg)
	first := (start+30*rate)/sim.spl + 1
	last := (stop - 8*rate) / sim.spl
	chart := make([][]uint8, last-first)
	lineArt := make([][]bool, last-first)
	for i, y := range ref.lineNo {
		if y >= first && y < last {
			chart[y-first] = ref.rows[i]
			mask := make([]bool, len(ref.rows[i]))
			for x, v := range ref.rows[i] {
				mask[x] = v < 64 || v > 192
			}
			lineArt[y-first] = mask
		}
	}
	for y := range chart {
		if chart[y] == nil {
			return nil, fmt.Errorf("reference picture is missing line %d", y+first)
		}
	}
	if dump != nil {
		dump("noise_reference.png", chart)
	}

	res := &wavNoiseResult{seconds: (stop - start) / rate, lines: len(chart), cleanRows: make([]int, len(vs))}
	base := calibrateShift(legacy, sim)
	shifts := make([]int, len(vs))
	// Where each variant's own clean decode puts the picture across the page.
	// Phasing in noise is judged against that, on the body of the picture.
	body := func(run *decodeRun) [][]uint8 {
		var rows [][]uint8
		for k, at := range run.rowAt {
			if at > start+45*rate && at < stop-8*rate {
				rows = append(rows, run.rows[k])
			}
		}
		return rows
	}
	cleanProfile := make([][]float64, len(vs))
	for i, v := range vs {
		shifts[i] = calibrateShift(v.cfg, sim) - base
		run := runDecoder(v.cfg, rate, seg)
		res.cleanRows[i] = len(run.rows)
		cleanProfile[i] = columnProfile(body(run), sim.width)
	}

	res.sum = make([][]wavNoiseTally, len(wavNoiseSNRs))
	for i := range res.sum {
		res.sum[i] = make([]wavNoiseTally, len(vs))
	}
	var mu sync.Mutex
	forEachTrial(len(wavNoiseSNRs), trials, func(c, trial int, rng *rand.Rand) {
		noisy := addNoise(seg, rate, power, wavNoiseSNRs[c], rng)
		for i, v := range vs {
			free := freeDecode(v.cfg, rate, noisy)
			for k := range free.lineNo {
				free.lineNo[k] -= first
			}
			img := scoreImage(free, chart, lineArt, shifts[i])

			run := runDecoder(v.cfg, rate, noisy)
			started, stopped := false, false
			for _, e := range run.events {
				if e.kind == MsgStart && e.at < start+10*rate {
					started = true
				}
				if e.kind == MsgStop && e.at > stop-10*rate {
					stopped = true
				}
			}
			aligned := false
			if rows := body(run); len(rows) > res.lines/4 {
				off := profileShift(columnProfile(rows, sim.width), cleanProfile[i])
				aligned = off >= -sim.width/50 && off <= sim.width/50
			}
			mu.Lock()
			s := &res.sum[c][i]
			if aligned {
				s.aligned++
			}
			s.img.corr += img.corr
			s.img.ber += img.ber
			s.img.lost += img.lost
			s.rows += float64(len(run.rows))
			if started {
				s.started++
			}
			if stopped {
				s.stopped++
			}
			if trial == 0 && dump != nil {
				dump(fmt.Sprintf("noise_%s_%s.png", fileSafe(snrLabel(wavNoiseSNRs[c])), fileSafe(v.name)), run.rows)
			}
			mu.Unlock()
		}
	})
	return res, nil
}

func TestWAVNoise(t *testing.T) {
	path := os.Getenv("WEFAX_WAV")
	if path == "" {
		t.Skip("set WEFAX_WAV to a recording of a complete, strong broadcast")
	}
	quietLogs(t)
	pcm, rate, err := readWAV(path)
	if err != nil {
		t.Fatal(err)
	}
	vs := variants()
	trials := envInt("WEFAX_TRIALS", 4)
	res, err := wavNoise(pcm, rate, vs, trials, func(name string, rows [][]uint8) { writePNG(t, name, rows) })
	if err != nil {
		t.Fatal(err)
	}
	sum := res.sum

	names := make([]string, len(wavNoiseSNRs))
	for i, s := range wavNoiseSNRs {
		names[i] = "added noise, SNR " + snrLabel(s)
	}
	n := float64(trials)
	corr := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%.3f", sum[c][v].img.corr/n) })
	ber := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%.2f", 100*sum[c][v].img.ber/n) })
	lost := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%.1f", 100*sum[c][v].img.lost/n) })
	started := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%d", sum[c][v].started) })
	stopped := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%d", sum[c][v].stopped) })
	aligned := metricTable(names, vs, func(c, v int) string { return fmt.Sprintf("%d", sum[c][v].aligned) })
	rows := metricTable(names, vs, func(c, v int) string {
		return fmt.Sprintf("%.0f%%", 100*sum[c][v].rows/n/float64(res.cleanRows[v]))
	})
	t.Logf("%s: broadcast of %d s, %d lines scored, %d trials per level\n\n"+
		"correlation with the original decoder's clean picture (free-running)\n%s\n"+
		"black/white pixels on the wrong side of mid-grey, %%\n%s\n"+
		"black pixels that came out white, %%\n%s\n"+
		"START found, out of %d\n%s\n"+
		"STOP found, out of %d\n%s\n"+
		"picture in the right place across the page (within 2%% of the clean decode), out of %d\n%s\n"+
		"rows delivered, as a share of what the same variant delivers without added noise\n%s",
		path, res.seconds, res.lines, trials, corr, ber, lost, trials, started, trials, stopped, trials, aligned, rows)
	corr.writeCSV(t, "noise_corr.csv")
	ber.writeCSV(t, "noise_ber.csv")
	rows.writeCSV(t, "noise_rows.csv")
}

package main

import (
	"math/rand"
	"testing"
)

// noiseOnly is sec seconds of the channel's noise with no signal, generated a
// minute at a time to keep the complex scratch buffer small.
func noiseOnly(c chanCfg, fs int, sec float64, rng *rand.Rand) []int16 {
	c.noSignal = true
	total := int(sec * float64(fs))
	out := make([]int16, 0, total)
	for len(out) < total {
		n := min(60*fs, total-len(out))
		out = append(out, c.apply(&transmission{sig: make([]complex128, n)}, fs, rng)...)
	}
	return out
}

// A chart whose STOP is lost runs on until the channel force-saves it at
// maxSaveRows.  The next broadcast's START must then begin a new chart: on
// 7880 kHz (2026-12-05) a false START on noise ran into the 30-minute cap, and
// the decoder, still believing itself mid-chart, ignored the real START that
// followed, so the whole next chart was thrown away.
//
// Only the decoder the program runs is checked.  The original one fails
// earlier: it takes the noise for a STOP and then misses the real START.
func TestStartAfterForcedSaveBeginsNewChart(t *testing.T) {
	if testing.Short() {
		t.Skip("decodes 32 minutes of audio")
	}
	quietLogs(t)
	sim := newFaxSim(simRate)
	ch := chanCfg{snrDB: 30}
	rng := rand.New(rand.NewSource(11))

	// First broadcast: START and phasing, a short chart, and no STOP.
	chart1, _ := testChart(sim.width, 40)
	first := ch.apply(sim.build(chart1, txOpts{preSec: 2.3, startTone: true, phasingLines: 60}), sim.fs, rng)

	// Noise past the cap, then a complete broadcast.
	gapSec := float64(maxSaveRows)*60/float64(sim.lpm) + 120
	gap := noiseOnly(ch, sim.fs, gapSec, rng)
	chart2, _ := testChart(sim.width, 200)
	tx2 := sim.build(chart2, fullBroadcast)
	second := ch.apply(tx2, sim.fs, rng)

	pcm := append(append(append([]int16{}, first...), gap...), second...)
	checkNewChart(t, "forced save", pcm, len(first)+len(gap), tx2, len(chart2))
}

// A chart whose STOP is lost, and the next broadcast following within
// seconds: the sustained START tone must begin a new chart rather than run the
// two together.  On 4610 kHz (2026-12-05) a false START on noise at 12:24
// swallowed the real chart that began at 12:47 this way.
func TestSustainedStartMidChartBeginsNewChart(t *testing.T) {
	quietLogs(t)
	sim := newFaxSim(simRate)
	chart1, _ := testChart(sim.width, 300)
	chart2, _ := testChart(sim.width, 150)
	for i, ch := range []chanCfg{
		{name: "awgn +20 dB", snrDB: 20},
		{name: "awgn +6 dB", snrDB: 6},
		{name: "awgn +0 dB", snrDB: 0},
		{name: "awgn -3 dB", snrDB: -3},
		{name: "flat fade +6 dB", snrDB: 6, fade: fadeFlat, dopplerHz: 0.5},
		{name: "2-path +6 dB", snrDB: 6, fade: fadeTwoPath, dopplerHz: 0.5, delayMs: 1},
	} {
		rng := rand.New(rand.NewSource(int64(20 + i)))
		first := ch.apply(sim.build(chart1, txOpts{preSec: 2.3, startTone: true, phasingLines: 60, postSec: 7}), sim.fs, rng)
		tx2 := sim.build(chart2, fullBroadcast)
		second := ch.apply(tx2, sim.fs, rng)
		checkNewChart(t, ch.name, append(append([]int16{}, first...), second...), len(first), tx2, len(chart2))
	}
}

// checkNewChart decodes pcm, in which a second broadcast tx2 begins at sample
// secondAt while the first chart is still in progress, and checks the second
// is received as a chart of its own.
func checkNewChart(t *testing.T, name string, pcm []int16, secondAt int, tx2 *transmission, rows2 int) {
	t.Helper()
	run := runDecoder(DefaultWEFAXConfig(), simRate, pcm)

	var starts, stops []int
	for _, e := range run.events {
		if e.kind == MsgStart {
			starts = append(starts, e.at)
		} else {
			stops = append(stops, e.at)
		}
	}
	// The first START, then exactly one more, during the second START tone.
	if len(starts) != 2 {
		t.Errorf("%s: %d START events at %v, want 2", name, len(starts), starts)
		return
	}
	if lo, hi := secondAt+tx2.startBeg, secondAt+tx2.imageBeg; starts[1] < lo || starts[1] > hi {
		t.Errorf("%s: second START reported at sample %d, want within the START tone %d..%d", name, starts[1], lo, hi)
	}

	// The second chart is numbered from the top again and arrives whole.
	var rows int
	first := -1
	for i, at := range run.rowAt {
		if at > starts[1] && at <= secondAt+tx2.stopEnd {
			if first < 0 {
				first = run.lineNo[i]
			}
			rows++
		}
	}
	if first > 5 {
		t.Errorf("%s: second chart's first line numbered %d, want it to restart near 0", name, first)
	}
	if rows < rows2-5 {
		t.Errorf("%s: second chart produced %d rows, want about %d", name, rows, rows2)
	}
	t.Logf("%s: STARTs at %v, STOPs %d, second chart %d rows from line %d", name, starts, len(stops), rows, first)
}

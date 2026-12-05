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
	secondAt := len(first) + len(gap)

	{
		v := variant{"default", DefaultWEFAXConfig()}
		run := runDecoder(v.cfg, sim.fs, pcm)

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
			t.Fatalf("%s: %d START events at %v, want 2", v.name, len(starts), starts)
		}
		if lo, hi := secondAt+tx2.startBeg, secondAt+tx2.imageBeg; starts[1] < lo || starts[1] > hi {
			t.Errorf("%s: second START reported at sample %d, want within the START tone %d..%d", v.name, starts[1], lo, hi)
		}
		if len(stops) == 0 || stops[len(stops)-1] < secondAt+tx2.stopBeg {
			t.Errorf("%s: second chart's STOP not reported (STOPs at %v)", v.name, stops)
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
			t.Errorf("%s: second chart's first line numbered %d, want it to restart near 0", v.name, first)
		}
		if rows < len(chart2)-5 {
			t.Errorf("%s: second chart produced %d rows, want about %d", v.name, rows, len(chart2))
		}
		t.Logf("%s: STARTs at %v, second chart %d rows from line %d", v.name, starts, rows, first)
	}
}

package main

// regression_test.go — the gate that keeps the decoder from getting worse.
//
// testdata/sensitivity_baseline.json records what the default decoder scores
// on every condition of the three sweeps and, when they are to hand, on the
// recordings off air. TestNoRegression runs the lot again and fails on any
// figure that is worse than the record.
//
//	WEFAX_SWEEP=1 go test -run TestNoRegression -v -timeout 60m .
//
// When a change makes things better the record is moved up to match, so the
// gain cannot be given back later:
//
//	WEFAX_SWEEP=1 WEFAX_BASELINE=write go test -run TestNoRegression -v -timeout 60m .
//
// which refuses if anything has got worse. (WEFAX_BASELINE=force records the
// results whatever they are; that is for a deliberate trade, and the diff of
// the baseline file is then the record of what was given up.)
//
// The recordings are too big for the repository. They are looked for in
// ./recordings, or the directory WEFAX_RECORDINGS names; any *.wav there is
// decoded, and one that holds a complete broadcast is also pushed down into
// noise as in wavnoise_test.go. Without them their figures are reported as
// unchecked rather than passed.
//
// The sweeps are seeded, so on one machine the figures repeat exactly. Across
// architectures the floating point differs in the last place, which is what
// the small allowances on the fidelity figures are for.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const (
	baselinePath   = "testdata/sensitivity_baseline.json"
	baselineTrials = 10
	recordTrials   = 4
)

// A metric's direction: which way is worse, and by how much it may move
// before that counts.
type direction struct {
	higherIsBetter bool
	exact          bool
	slack          float64
}

var (
	moreIsBetter = direction{higherIsBetter: true}
	lessIsBetter = direction{}
	exactly      = direction{exact: true}
	corrMetric   = direction{higherIsBetter: true, slack: 0.002}
	berMetric    = direction{slack: 0.1} // percentage points
	lostMetric   = direction{slack: 0.3} // percentage points
	shareMetric  = direction{higherIsBetter: true, slack: 0.5}

	// A recording's row count moves by a few lines with exactly when the tones
	// are recognised: sooner, and fewer lines of STOP tone are taken for
	// picture; later, and fewer phasing lines are. Neither is the picture
	// getting better or worse, so the count is held to a band, not ratcheted.
	rowsMetric = direction{exact: true, slack: 12}
)

type measured struct {
	value float64
	dir   direction
}

type baselineFile struct {
	Note    string             `json:"note"`
	Trials  int                `json:"trials"`
	Metrics map[string]float64 `json:"metrics"`
}

func recordingsDir() string {
	if d := os.Getenv("WEFAX_RECORDINGS"); d != "" {
		return d
	}
	return "recordings"
}

// measureAll runs everything the gate covers on the default decoder.
func measureAll(t *testing.T) map[string]measured {
	m := map[string]measured{}
	vs := []variant{{"default", DefaultWEFAXConfig()}}
	n := float64(baselineTrials)

	names, img := imageSweep(t, vs, baselineTrials)
	for c, name := range names {
		m["picture correlation | "+name] = measured{img[c][0].corr / n, corrMetric}
		m["line-art errors % | "+name] = measured{100 * img[c][0].ber / n, berMetric}
		m["black line art lost % | "+name] = measured{100 * img[c][0].lost / n, lostMetric}
	}
	names, syn := syncSweep(vs, baselineTrials)
	for c, name := range names {
		s := syn[c][0]
		m["START found | "+name] = measured{float64(s.started), moreIsBetter}
		m["picture aligned | "+name] = measured{float64(s.phased), moreIsBetter}
		m["received whole | "+name] = measured{float64(s.complete), moreIsBetter}
		m["STOP found | "+name] = measured{float64(s.stopped), moreIsBetter}
		m["false STOP mid-picture | "+name] = measured{float64(s.falseStop), lessIsBetter}
	}
	names, fa := falseAlarmSweep(vs, baselineTrials)
	for c, name := range names {
		m["false START | "+name] = measured{float64(fa[c][0].starts), lessIsBetter}
		m["false STOP | "+name] = measured{float64(fa[c][0].stops), lessIsBetter}
	}

	files, _ := filepath.Glob(filepath.Join(recordingsDir(), "*.wav"))
	sort.Strings(files)
	for _, path := range files {
		pcm, rate, err := readWAV(path)
		if err != nil {
			t.Fatalf("%v", err)
		}
		tag := "recording " + filepath.Base(path)
		run := runDecoder(vs[0].cfg, rate, pcm)
		starts, stops := episodes(run, rate)
		// How many STARTs and STOPs a recording holds is a fact about the
		// recording: one more is a false alarm, one fewer a miss.
		m[tag+" | STARTs reported"] = measured{float64(starts), exactly}
		m[tag+" | STOPs reported"] = measured{float64(stops), exactly}
		m[tag+" | rows delivered"] = measured{float64(len(run.rows)), rowsMetric}

		res, err := wavNoise(pcm, rate, vs, recordTrials, nil)
		if err != nil {
			continue // no complete broadcast in this one
		}
		k := float64(recordTrials)
		for c, snr := range wavNoiseSNRs {
			s := res.sum[c][0]
			at := " | with noise added, SNR " + snrLabel(snr)
			m[tag+at+" | picture correlation"] = measured{s.img.corr / k, corrMetric}
			m[tag+at+" | black/white errors %"] = measured{100 * s.img.ber / k, berMetric}
			m[tag+at+" | black pixels lost %"] = measured{100 * s.img.lost / k, lostMetric}
			m[tag+at+" | START found"] = measured{float64(s.started), moreIsBetter}
			m[tag+at+" | STOP found"] = measured{float64(s.stopped), moreIsBetter}
			m[tag+at+" | picture aligned"] = measured{float64(s.aligned), moreIsBetter}
			m[tag+at+" | rows delivered %"] = measured{100 * s.rows / k / float64(res.cleanRows[0]), shareMetric}
		}
	}
	return m
}

func TestNoRegression(t *testing.T) {
	requireSweep(t)
	mode := os.Getenv("WEFAX_BASELINE")

	var base baselineFile
	if raw, err := os.ReadFile(baselinePath); err == nil {
		if err := json.Unmarshal(raw, &base); err != nil {
			t.Fatalf("%s: %v", baselinePath, err)
		}
	} else if mode == "" {
		t.Fatalf("no baseline at %s; record one with WEFAX_BASELINE=write", baselinePath)
	}

	got := measureAll(t)

	var worse, better, unchecked, added []string
	for name, want := range base.Metrics {
		g, ok := got[name]
		if !ok {
			unchecked = append(unchecked, name)
			continue
		}
		diff := g.value - want
		if !g.dir.higherIsBetter {
			diff = -diff
		}
		line := fmt.Sprintf("%s: %.4g, recorded %.4g", name, g.value, want)
		switch {
		case g.dir.exact && math.Abs(g.value-want) > g.dir.slack:
			worse = append(worse, line)
		case g.dir.exact:
		case diff < -g.dir.slack:
			worse = append(worse, line)
		case diff > g.dir.slack:
			better = append(better, line)
		}
	}
	for name := range got {
		if _, ok := base.Metrics[name]; !ok {
			added = append(added, name)
		}
	}
	for _, l := range [][]string{worse, better, unchecked, added} {
		sort.Strings(l)
	}

	t.Logf("%d figures measured, %d recorded: %d worse, %d better, %d not checked, %d new",
		len(got), len(base.Metrics), len(worse), len(better), len(unchecked), len(added))
	if len(better) > 0 {
		t.Logf("better than recorded:\n  %s", strings.Join(better, "\n  "))
	}
	if len(unchecked) > 0 {
		recs := map[string]bool{}
		for _, name := range unchecked {
			recs[strings.SplitN(name, " | ", 2)[0]] = true
		}
		t.Logf("NOT CHECKED: %d recorded figures for %d source(s) that could not be run here (recordings are looked for in %q)",
			len(unchecked), len(recs), recordingsDir())
	}
	if len(worse) > 0 && mode != "force" {
		t.Errorf("worse than recorded:\n  %s", strings.Join(worse, "\n  "))
	}

	if mode != "write" && mode != "force" {
		if len(added) > 0 {
			t.Logf("%d figures have no record yet; WEFAX_BASELINE=write adds them", len(added))
		}
		return
	}
	if t.Failed() {
		t.Log("baseline left as it was")
		return
	}
	// Figures that could not be measured here keep their record.
	out := baselineFile{
		Note:    "Recorded by TestNoRegression (WEFAX_BASELINE=write). See regression_test.go.",
		Trials:  baselineTrials,
		Metrics: map[string]float64{},
	}
	for _, name := range unchecked {
		out.Metrics[name] = base.Metrics[name]
	}
	for name, g := range got {
		out.Metrics[name] = g.value
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(baselinePath, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("baseline recorded: %d figures in %s", len(out.Metrics), baselinePath)
}

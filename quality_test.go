package main

import (
	"math/rand"
	"testing"
)

func TestQualityTellsChartFromNoise(t *testing.T) {
	quietLogs(t)
	sim := newFaxSim(simRate)
	chart, _ := testChart(sim.width, 400)

	// The test chart decoded off a clean channel, and the same with nothing
	// but noise on the channel.
	tx := sim.build(chart, txOpts{})
	clean := freeDecode(DefaultWEFAXConfig(), simRate, chanCfg{snrDB: 20}.apply(tx, simRate, rand.New(rand.NewSource(1))))
	noise := freeDecode(DefaultWEFAXConfig(), simRate, chanCfg{snrDB: 20, noSignal: true}.apply(tx, simRate, rand.New(rand.NewSource(2))))

	if q := chartQuality(clean.rows[4:]); qualityClass(q) != qualityClassGood {
		t.Errorf("clean chart scored %.2f (%s), want good", q, qualityClass(q))
	}
	if q := chartQuality(noise.rows[4:]); qualityClass(q) != qualityClassGarbage {
		t.Errorf("noise scored %.2f (%s), want garbage", q, qualityClass(q))
	}
}

func TestQualityOfBlankAndTinyPictures(t *testing.T) {
	blank := make([][]byte, 300)
	for i := range blank {
		blank[i] = make([]byte, 1809)
		for x := range blank[i] {
			blank[i][x] = 255
		}
	}
	if q := chartQuality(blank); q != 0 {
		t.Errorf("blank picture scored %.2f, want 0", q)
	}
	if q := chartQuality(blank[:10]); q != 0 {
		t.Errorf("picture shorter than a tile scored %.2f, want 0", q)
	}
}

func TestQualityClassBoundaries(t *testing.T) {
	for _, c := range []struct {
		score float64
		want  string
	}{{0, "garbage"}, {0.29, "garbage"}, {0.30, "partial"}, {0.74, "partial"}, {0.75, "good"}, {1, "good"}} {
		if got := qualityClass(c.score); got != c.want {
			t.Errorf("qualityClass(%.2f) = %s, want %s", c.score, got, c.want)
		}
	}
}

func TestListFiltersByQuality(t *testing.T) {
	s := &imageStore{byID: map[string]*imageRecord{}}
	score := func(q float64) *float64 { return &q }
	for _, r := range []*imageRecord{
		{ID: "g", Label: "a", Quality: score(0.9), QualityClass: qualityClassGood},
		{ID: "p", Label: "a", Quality: score(0.5), QualityClass: qualityClassPartial},
		{ID: "x", Label: "a", Quality: score(0.1), QualityClass: qualityClassGarbage},
		{ID: "u", Label: "a"}, // not yet scored: always shown
	} {
		s.add(r)
	}
	ids := func(min string) string {
		var out string
		for _, r := range s.list("", min, 0, 0) {
			out += r.ID
		}
		return out
	}
	for min, want := range map[string]string{"": "uxpg", qualityClassGarbage: "uxpg", qualityClassPartial: "upg", qualityClassGood: "ug"} {
		if got := ids(min); got != want {
			t.Errorf("list(min %q) = %s, want %s", min, got, want)
		}
	}
}

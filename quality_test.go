package main

import (
	"encoding/json"
	"image"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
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

// A chart with plain paper below it, the paper carrying a few stray specks,
// is good: the specked paper is blank, not noise.  A clean DWD schedule page,
// a third of it paper, once scored 0.63 this way.
func TestQualityIgnoresSpeckedPaper(t *testing.T) {
	quietLogs(t)
	sim := newFaxSim(simRate)
	chart, _ := testChart(sim.width, 400)
	clean := freeDecode(DefaultWEFAXConfig(), simRate,
		chanCfg{snrDB: 20}.apply(sim.build(chart, txOpts{}), simRate, rand.New(rand.NewSource(1))))
	rows := clean.rows[4:]

	rng := rand.New(rand.NewSource(3))
	paper := make([][]byte, 2*qualityTileH*2)
	for i := range paper {
		paper[i] = make([]byte, len(rows[0]))
		for x := range paper[i] {
			paper[i][x] = 255
		}
	}
	// About one speck per tile, two lines tall so that the median keeps it.
	tiles := len(paper) / qualityTileH * (len(rows[0]) / qualityTileW)
	for k := 0; k < tiles; k++ {
		y, x := rng.Intn(len(paper)-1), rng.Intn(len(rows[0]))
		paper[y][x], paper[y+1][x] = 0, 0
	}
	rows = append(append([][]byte{}, rows...), paper...)

	if q := chartQuality(rows); qualityClass(q) != qualityClassGood {
		t.Errorf("chart over specked paper scored %.2f (%s), want good", q, qualityClass(q))
	}
}

// Saved images scored under older rules, or not at all, are scored again;
// those scored under the current rules are left alone.
func TestRescoreStaleRescoresOldScores(t *testing.T) {
	quietLogs(t)
	sim := newFaxSim(simRate)
	chart, _ := testChart(sim.width, 400)
	clean := freeDecode(DefaultWEFAXConfig(), simRate,
		chanCfg{snrDB: 20}.apply(sim.build(chart, txOpts{}), simRate, rand.New(rand.NewSource(1))))
	rows := clean.rows[4:]

	dir := t.TempDir()
	gray := image.NewGray(image.Rect(0, 0, len(rows[0]), len(rows)))
	for y, r := range rows {
		copy(gray.Pix[y*gray.Stride:], r)
	}
	f, err := os.Create(filepath.Join(dir, "chart.png"))
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, gray); err != nil {
		t.Fatal(err)
	}
	f.Close()

	store := newImageStore(dir, newSSEHub())
	score := func(q float64) *float64 { return &q }
	recs := []*imageRecord{
		{ID: "old", Filename: "chart.png", Quality: score(0.1), QualityClass: qualityClassGarbage},
		{ID: "none", Filename: "chart.png"},
		{ID: "current", Filename: "chart.png", Quality: score(0.5), QualityClass: qualityClassPartial,
			QualityVersion: qualityVersion},
	}
	for _, r := range recs {
		store.add(r)
	}

	store.rescoreStale()

	for id, want := range map[string]string{"old": qualityClassGood, "none": qualityClassGood, "current": qualityClassPartial} {
		r := store.byID[id]
		if r.QualityClass != want || r.QualityVersion != qualityVersion {
			t.Errorf("%s: class %q version %d, want %q version %d", id, r.QualityClass, r.QualityVersion, want, qualityVersion)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "chart.json"))
	if err != nil {
		t.Fatalf("no sidecar written: %v", err)
	}
	var side imageRecord
	if err := json.Unmarshal(data, &side); err != nil || side.QualityVersion != qualityVersion {
		t.Errorf("sidecar quality_version %d (%v), want %d", side.QualityVersion, err, qualityVersion)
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

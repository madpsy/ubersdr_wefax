package main

// bench_test.go — what the decoder costs to run.
//
//	go test -run '^$' -bench Decoder -benchmem .
//
// Each benchmark decodes one minute of a noisy synthetic broadcast, so the
// "x-realtime" figure is how many channels one core could decode at once.

import (
	"math/rand"
	"testing"
)

func benchDecoder(b *testing.B, cfg WEFAXConfig) {
	quietBench(b)
	sim := newFaxSim(simRate)
	chart, _ := testChart(sim.width, 120)
	pcm := chanCfg{snrDB: 6}.apply(sim.build(chart, txOpts{}), sim.fs, rand.New(rand.NewSource(1)))
	pcm = pcm[:60*sim.fs]
	d := NewWEFAXDecoder(sim.fs, cfg)
	out := make(chan []byte, 4096)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for off := 0; off < len(pcm); off += 240 {
			d.processSamples(pcm[off:off+240], out)
		}
		for len(out) > 0 {
			<-out
		}
	}
	b.ReportMetric(60/(b.Elapsed().Seconds()/float64(b.N)), "x-realtime")
}

func BenchmarkDecoderDefault(b *testing.B) { benchDecoder(b, DefaultWEFAXConfig()) }

func BenchmarkDecoderLegacy(b *testing.B) {
	cfg := DefaultWEFAXConfig()
	cfg.PreFilterHz, cfg.VideoSmoothPx, cfg.RobustTones, cfg.AudioTones, cfg.AveragedPhasing = 0, 0, false, false, false
	benchDecoder(b, cfg)
}

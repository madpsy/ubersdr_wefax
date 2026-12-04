package main

// live_test.go — the decoder variants side by side on live audio.
//
// A running instance of this program serves each channel's audio, exactly as
// its own decoder receives it, at /api/audio/preview. TestLiveCompare takes one
// such stream per channel and feeds every variant from it, so the variants and
// the instance itself are all decoding the same samples, and the pictures
// written here show what each variant made of a broadcast the instance's own
// gallery also has.
//
//	WEFAX_LIVE=http://host:6094 WEFAX_OUT=dir WEFAX_VARIANTS=legacy,default \
//	    go test -run TestLiveCompare -v -timeout 0 .
//
//	WEFAX_LIVE_MINUTES=n  how long to run (default 60)
//	WEFAX_LIVE_LABELS=a,b channels to follow (default all the instance has)
//
// Each picture is written as <label>_<start time>_<variant>.png when it ends,
// the audio as <label>_<start time>.wav for replaying through TestWAVCompare,
// and every START, STOP and saved picture is appended to live.log.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// liveDecoder mirrors what channel.go does with the decoder's messages: a
// START opens a picture, a STOP closes it, and maxSaveRows closes one whose
// STOP never came.
type liveDecoder struct {
	name    string
	dec     *WEFAXDecoder
	out     chan []byte
	rows    [][]uint8
	open    bool
	started time.Time
}

type liveLog struct {
	mu sync.Mutex
	f  *os.File
	t  *testing.T
}

func (l *liveLog) printf(format string, args ...interface{}) {
	line := time.Now().UTC().Format("15:04:05") + " " + fmt.Sprintf(format, args...)
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintln(l.f, line)
	l.t.Log(line)
}

func (ld *liveDecoder) save(dir, label, why string, lg *liveLog) {
	rows := ld.rows
	ld.rows, ld.open = nil, false
	if len(rows) == 0 {
		return
	}
	name := fmt.Sprintf("%s_%s_%s.png", fileSafe(label), ld.started.UTC().Format("150405"), fileSafe(ld.name))
	img := image.NewGray(image.Rect(0, 0, len(rows[0]), len(rows)))
	for y, r := range rows {
		copy(img.Pix[y*img.Stride:], r)
	}
	f, err := os.Create(filepath.Join(dir, name))
	if err == nil {
		err = png.Encode(f, img)
		f.Close()
	}
	if err != nil {
		lg.printf("%s %-13s could not save picture: %v", label, ld.name, err)
		return
	}
	lg.printf("%s %-13s picture saved (%s): %d rows -> %s", label, ld.name, why, len(rows), name)
}

func (ld *liveDecoder) feed(pcm []int16, dir, label string, lg *liveLog) {
	ld.dec.processSamples(pcm, ld.out)
	for len(ld.out) > 0 {
		msg := <-ld.out
		switch msg[0] {
		case MsgStart:
			if ld.open {
				ld.save(dir, label, "next START arrived", lg)
			}
			ld.open, ld.started = true, time.Now()
			lg.printf("%s %-13s START", label, ld.name)
		case MsgStop:
			if ld.open {
				lg.printf("%s %-13s STOP", label, ld.name)
				ld.save(dir, label, "STOP", lg)
			}
		case MsgImageLine:
			if !ld.open {
				continue
			}
			ld.rows = append(ld.rows, msg[9:])
			if len(ld.rows) >= maxSaveRows {
				ld.save(dir, label, "no STOP by the row limit", lg)
			}
		}
	}
}

// followChannel streams one channel's audio until the deadline, reconnecting
// if the stream drops.
func followChannel(base, label, dir string, vs []variant, until time.Time, lg *liveLog) {
	var decoders []*liveDecoder
	var wav *os.File
	defer func() {
		for _, ld := range decoders {
			ld.save(dir, label, "run ended mid-picture", lg)
		}
		if wav != nil {
			wav.Close()
		}
	}()

	client := &http.Client{}
	for time.Now().Before(until) {
		resp, err := client.Get(base + "/api/audio/preview?label=" + url.QueryEscape(label))
		if err != nil {
			lg.printf("%s connect: %v", label, err)
			time.Sleep(3 * time.Second)
			continue
		}
		header := make([]byte, 44)
		if _, err := io.ReadFull(resp.Body, header); err != nil || resp.StatusCode != 200 || string(header[:4]) != "RIFF" {
			lg.printf("%s no audio stream (HTTP %d, %v)", label, resp.StatusCode, err)
			resp.Body.Close()
			time.Sleep(3 * time.Second)
			continue
		}
		rate := int(binary.LittleEndian.Uint32(header[24:]))
		if decoders == nil {
			for _, v := range vs {
				decoders = append(decoders, &liveDecoder{name: v.name, dec: NewWEFAXDecoder(rate, v.cfg), out: make(chan []byte, 256)})
			}
			name := fmt.Sprintf("%s_%s.wav", fileSafe(label), time.Now().UTC().Format("150405"))
			if wav, err = os.Create(filepath.Join(dir, name)); err == nil {
				wav.Write(header)
			}
			lg.printf("%s receiving audio at %d Hz, recording to %s", label, rate, name)
		} else {
			lg.printf("%s stream reconnected", label)
		}

		buf := make([]byte, 4800)
		var carry []byte
		for time.Now().Before(until) {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				if wav != nil {
					wav.Write(buf[:n])
				}
				carry = append(carry, buf[:n]...)
				pcm := make([]int16, len(carry)/2)
				for i := range pcm {
					pcm[i] = int16(binary.LittleEndian.Uint16(carry[2*i:]))
				}
				carry = carry[2*len(pcm):]
				for _, ld := range decoders {
					ld.feed(pcm, dir, label, lg)
				}
			}
			if err != nil {
				lg.printf("%s stream ended: %v", label, err)
				break
			}
		}
		resp.Body.Close()
	}
}

func TestLiveCompare(t *testing.T) {
	base := strings.TrimRight(os.Getenv("WEFAX_LIVE"), "/")
	if base == "" {
		t.Skip("set WEFAX_LIVE to the address of a running instance")
	}
	dir := os.Getenv("WEFAX_OUT")
	if dir == "" {
		t.Fatal("set WEFAX_OUT to the directory the pictures should go in")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	quietLogs(t)

	var labels []string
	if v := os.Getenv("WEFAX_LIVE_LABELS"); v != "" {
		labels = strings.Split(v, ",")
	} else {
		resp, err := http.Get(base + "/api/channels")
		if err != nil {
			t.Fatal(err)
		}
		var chans []struct {
			Label string `json:"label"`
		}
		err = json.NewDecoder(resp.Body).Decode(&chans)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("channel list: %v", err)
		}
		for _, c := range chans {
			labels = append(labels, c.Label)
		}
	}
	if len(labels) == 0 {
		t.Fatal("the instance has no channels")
	}

	f, err := os.OpenFile(filepath.Join(dir, "live.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lg := &liveLog{f: f, t: t}

	vs := variants()
	until := time.Now().Add(time.Duration(envInt("WEFAX_LIVE_MINUTES", 60)) * time.Minute)
	lg.printf("following %v until %s UTC with %d variant(s)", labels, until.UTC().Format("15:04"), len(vs))

	var wg sync.WaitGroup
	for _, label := range labels {
		wg.Add(1)
		go func(label string) {
			defer wg.Done()
			followChannel(base, label, dir, vs, until, lg)
		}(label)
	}
	wg.Wait()
}

// TestRecordDirect records frequencies straight from an UberSDR server, one
// WAV per frequency, through the same client code the program uses. It is for
// capturing a station on a frequency no instance is following: a stronger
// frequency carrying the same chart as a weak one gives the weak one's decodes
// something to be scored against.
//
//	WEFAX_DIRECT=ws://host:8080/ws WEFAX_DIRECT_FREQS=3855000,2618500 WEFAX_OUT=dir \
//	    go test -run TestRecordDirect -v -timeout 0 .
//
//	WEFAX_LIVE_MINUTES=n  how long to record (default 60)
//	WEFAX_DIRECT_PASS     the server's bypass password, if it needs one
func TestRecordDirect(t *testing.T) {
	server := os.Getenv("WEFAX_DIRECT")
	freqs := os.Getenv("WEFAX_DIRECT_FREQS")
	dir := os.Getenv("WEFAX_OUT")
	if server == "" || freqs == "" || dir == "" {
		t.Skip("set WEFAX_DIRECT, WEFAX_DIRECT_FREQS and WEFAX_OUT")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	quietLogs(t)
	until := time.Now().Add(time.Duration(envInt("WEFAX_LIVE_MINUTES", 60)) * time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), until)
	defer cancel()

	var wg sync.WaitGroup
	for _, f := range strings.Split(freqs, ",") {
		hz, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil {
			t.Fatalf("frequency %q: %v", f, err)
		}
		inst := newInstance(hz, int(DefaultWEFAXConfig().Carrier), "usb", server, os.Getenv("WEFAX_DIRECT_PASS"))
		go inst.start(ctx)
		wg.Add(1)
		go func(inst *instance) {
			defer wg.Done()
			var w *os.File
			var bytes uint32
			defer func() {
				if w == nil {
					return
				}
				// Fill in the sizes now that they are known.
				hdr := make([]byte, 4)
				binary.LittleEndian.PutUint32(hdr, bytes+36)
				w.WriteAt(hdr, 4)
				binary.LittleEndian.PutUint32(hdr, bytes)
				w.WriteAt(hdr, 40)
				w.Close()
			}()
			for {
				select {
				case <-ctx.Done():
					return
				case pcm := <-inst.AudioCh:
					if w == nil {
						inst.streamMu.RLock()
						rate := inst.streamSampleRate
						inst.streamMu.RUnlock()
						name := filepath.Join(dir, fmt.Sprintf("%d_%s.wav", inst.freqHz, time.Now().UTC().Format("150405")))
						var err error
						if w, err = os.Create(name); err != nil {
							t.Errorf("%v", err)
							return
						}
						hdr := make([]byte, 44)
						copy(hdr, "RIFF")
						copy(hdr[8:], "WAVEfmt ")
						binary.LittleEndian.PutUint32(hdr[16:], 16)
						binary.LittleEndian.PutUint16(hdr[20:], 1)
						binary.LittleEndian.PutUint16(hdr[22:], 1)
						binary.LittleEndian.PutUint32(hdr[24:], uint32(rate))
						binary.LittleEndian.PutUint32(hdr[28:], uint32(2*rate))
						binary.LittleEndian.PutUint16(hdr[32:], 2)
						binary.LittleEndian.PutUint16(hdr[34:], 16)
						copy(hdr[36:], "data")
						w.Write(hdr)
						t.Logf("%d Hz: recording at %d Hz to %s", inst.freqHz, rate, name)
					}
					n, _ := w.Write(pcm)
					bytes += uint32(n)
				}
			}
		}(inst)
	}
	wg.Wait()
}

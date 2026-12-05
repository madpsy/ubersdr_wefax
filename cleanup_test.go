package main

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// snrDBGoodV4 is a strong fax on the passband-SNR scale: 7880 kHz measured a
// median of 32.67 dB. 30 is the conservative end of that.
const snrDBGoodV4 = 30.0

func recordWithSNR(id string, protocol int, avgDB float32, savedAt time.Time) *imageRecord {
	return &imageRecord{
		ID:            id,
		Label:         "7880000_usb",
		Filename:      id + ".png",
		ThumbFile:     id + "_thumb.png",
		SavedAt:       savedAt,
		Lines:         1200,
		Width:         1809,
		AudioProtocol: protocol,
		SNR:           SNRStats{Count: 600, AvgDB: avgDB},
	}
}

// The garbage worker deletes only images classed as garbage, and only once
// they are older than its age; good, partly readable and unscored images are
// left for the age worker.
func TestRunGarbageCleanupDeletesOnlyOldGarbage(t *testing.T) {
	dir := t.TempDir()
	store := newImageStore(dir, newSSEHub())
	old := time.Now().Add(-8 * 24 * time.Hour)
	recent := time.Now().Add(-6 * 24 * time.Hour)
	score := func(q float64) *float64 { return &q }
	recs := map[string]*imageRecord{}
	for _, c := range []struct {
		id    string
		at    time.Time
		q     *float64
		class string
	}{
		{"old-garbage", old, score(0.05), qualityClassGarbage},
		{"recent-garbage", recent, score(0.05), qualityClassGarbage},
		{"old-partial", old, score(0.5), qualityClassPartial},
		{"old-good", old, score(0.9), qualityClassGood},
		{"old-unscored", old, nil, ""},
	} {
		r := recordWithSNR(c.id, 4, snrDBGoodV4, c.at)
		r.Quality, r.QualityClass = c.q, c.class
		for _, name := range []string{r.Filename, r.ThumbFile, c.id + ".json"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		store.add(r)
		recs[c.id] = r
	}

	runGarbageCleanup(store, dir, 7)

	for id := range recs {
		_, kept := store.byID[id]
		_, statErr := os.Stat(filepath.Join(dir, id+".png"))
		want := id != "old-garbage"
		if kept != want || (statErr == nil) != want {
			t.Errorf("%s: kept in store %v, PNG on disk %v; want %v", id, kept, statErr == nil, want)
		}
	}
}

// The marker has to be written by the real save path and to survive a round
// trip through the sidecar, because the sidecar is what the store reads back
// after a restart. If saveImage stops stamping, every new record reads as
// pre-migration: the low-SNR worker quietly stops pruning anything, forever,
// and no other test would notice.
func TestSaveImageStampsTheAudioProtocol(t *testing.T) {
	dir := t.TempDir()
	store := &imageStore{
		byID:      map[string]*imageRecord{},
		deleted:   map[string]struct{}{},
		hub:       newSSEHub(),
		outputDir: dir,
	}

	rows := make([][]byte, 4)
	for i := range rows {
		rows[i] = make([]byte, 8)
	}
	img := &inProgressImage{
		rows:      rows,
		startedAt: time.Now().Add(-time.Minute),
		freqHz:    7880000,
		audioMode: "usb",
		label:     "7880000_usb",
		snr:       SNRStats{Count: 600, AvgDB: snrDBGoodV4},
	}

	if err := saveImage(img, store, store.hub); err != nil {
		t.Fatalf("saveImage: %v", err)
	}

	// In memory.
	if len(store.records) != 1 {
		t.Fatalf("store holds %d records, want 1", len(store.records))
	}
	saved := store.records[0]
	if saved.AudioProtocol < 3 {
		t.Fatalf("saveImage stamped audio_protocol = %d; records on the passband-SNR "+
			"scale must be marked >= 3 or the gallery colours their SNR on the old scale",
			saved.AudioProtocol)
	}

	// And on disk, which is what survives a restart.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	var sidecar string
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".json" {
			sidecar = filepath.Join(dir, e.Name())
		}
	}
	if sidecar == "" {
		t.Fatal("saveImage wrote no JSON sidecar")
	}
	data, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	var readBack imageRecord
	if err := json.Unmarshal(data, &readBack); err != nil {
		t.Fatalf("unmarshal sidecar: %v", err)
	}
	if readBack.AudioProtocol != saved.AudioProtocol {
		t.Errorf("sidecar audio_protocol = %d, want %d", readBack.AudioProtocol, saved.AudioProtocol)
	}
	if readBack.QualityClass == "" || readBack.Quality == nil {
		t.Error("sidecar has no quality score")
	}
}

// ---------------------------------------------------------------------------
// Per-line SNR on the wire
// ---------------------------------------------------------------------------

// On the passband-SNR scale 0 dB and below are ordinary readings from a weak
// signal, so 0 can no longer double as "no measurement". handleImageLine sends
// null instead, and the client tests for null rather than for > 0. If this
// regresses, every genuinely weak line is silently redrawn with the channel
// average instead of its own value.
func TestFaxLineSNRIsNullOnlyWhenUnmeasured(t *testing.T) {
	inst := newInstance(7880000, 1900, "usb", "ws://example.invalid/ws", "")
	ch := newWefaxChannel(inst, WEFAXConfig{}, &imageStore{
		byID:    map[string]*imageRecord{},
		deleted: map[string]struct{}{},
		hub:     newSSEHub(),
	}, newSSEHub())
	ch.currentImg = &inProgressImage{label: ch.label}

	// One image line: type byte, line number, width, then the pixels.
	msg := make([]byte, 9+4)
	binary.BigEndian.PutUint32(msg[1:5], 1)
	binary.BigEndian.PutUint32(msg[5:9], 4)

	lineSNR := func() (interface{}, bool) {
		sub := ch.hub.subscribe(ch.label)
		defer ch.hub.unsubscribe(sub)
		ch.handleImageLine(msg)
		for {
			select {
			case ev := <-sub.ch:
				if ev.Event != "fax_line" {
					continue
				}
				data, ok := ev.Data.(map[string]interface{})
				if !ok {
					t.Fatalf("fax_line Data is %T", ev.Data)
				}
				v, present := data["snr_db"]
				return v, present
			case <-time.After(2 * time.Second):
				t.Fatal("no fax_line event")
				return nil, false
			}
		}
	}

	// No measurement yet: the field is present but null.
	v, present := lineSNR()
	if !present {
		t.Fatal("fax_line carried no snr_db field at all")
	}
	if v != nil {
		t.Errorf("snr_db = %v with no measurement, want nil "+
			"(0 is a real reading on the passband-SNR scale and must not be the sentinel)", v)
	}

	// A real measurement of exactly 0 dB must come through as 0, not as null
	// and not be suppressed. baseband == noise is 0 dB SNR.
	inst.snrAccum.add(-40, -40)
	v, _ = lineSNR()
	f, ok := v.(float32)
	if !ok {
		t.Fatalf("snr_db = %v (%T) for a real 0 dB measurement, want a float32 0", v, v)
	}
	if f != 0 {
		t.Errorf("snr_db = %v, want 0", f)
	}

	// And a negative one, which the old `> 0` client check would have dropped.
	inst.snrAccum.drain()
	inst.snrAccum.add(-50, -44) // -6 dB
	v, _ = lineSNR()
	if f, ok := v.(float32); !ok || f >= 0 {
		t.Errorf("snr_db = %v for a -6 dB measurement, want a negative float32", v)
	}
}

// The partial, SNR and age workers run concurrently and can each select the
// same record. The second deletion used to compute
// make([]*imageRecord, 0, len(store.records)-1) against an already-emptied
// store and panic with "makeslice: cap out of range", taking the whole
// container down. A record that is already gone must be a no-op.
func TestDeleteRecordFilesTwiceDoesNotPanic(t *testing.T) {
	dir := t.TempDir()
	store := newImageStore(dir, newSSEHub())
	rec := recordWithSNR("dup", 4, snrDBGoodV4, time.Now().Add(-60*24*time.Hour))
	store.add(rec)

	deleteRecordFiles(store, dir, rec, "partial")
	deleteRecordFiles(store, dir, rec, "older than 30 days")

	if len(store.records) != 0 || len(store.byID) != 0 {
		t.Fatalf("store not empty: %d records, %d byID", len(store.records), len(store.byID))
	}
	if _, ok := store.deleted["dup"]; !ok {
		t.Fatal("record not marked deleted")
	}
}

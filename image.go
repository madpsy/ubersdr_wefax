// image.go — image assembler: save completed fax images as PNG + JSON sidecar,
// maintain the in-memory imageStore, and notify SSE clients.
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/nathm8/ubersdr_wefax/internal/pcmv4"
)

// ---------------------------------------------------------------------------
// imageRecord — metadata for one completed fax image
// ---------------------------------------------------------------------------

type imageRecord struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	FreqHz    int       `json:"freq_hz"`
	AudioMode string    `json:"audio_mode"`
	StartedAt time.Time `json:"started_at"`
	SavedAt   time.Time `json:"saved_at"`
	Lines     int       `json:"lines"`
	Width     int       `json:"width"`
	Filename  string    `json:"filename"`   // PNG filename (basename)
	ThumbFile string    `json:"thumb_file"` // thumbnail filename (basename)
	SNR       SNRStats  `json:"snr"`        // signal quality over the receive
	// Decode completeness — how many lines were decoded vs. the expected full
	// frame height.  Used by the frontend to scale the SNR quality bar.
	// Old sidecars without these fields read back as 0 (omitempty).
	ImageHeight  int `json:"image_height,omitempty"`
	LinesDecoded int `json:"lines_decoded,omitempty"`

	// AudioProtocol is the UberSDR audio protocol version whose packet header
	// produced the figures in SNR, and so which SCALE those figures are on.
	//
	// It exists because the meaning of the header's noise field changed at
	// version 3: version 2 carried a noise density in dBFS/Hz, making
	// baseband - noise an S/N0 in dB·Hz, while version 3 and up carry the noise
	// power in the passband, making the same subtraction a true SNR some 34.7 dB
	// lower for the same signal.  Sidecars written on either side of that change
	// are numerically incomparable and there is nothing else in them to tell
	// which is which.
	//
	// 0 means the sidecar predates this field, i.e. the image was recorded
	// before the version 4 migration and is on the old scale.
	AudioProtocol int `json:"audio_protocol,omitempty"`

	// Slant and margin correction (align.go).  Line y was moved left by
	// round(AlignShift + AlignSlant*y) pixels, wrapping.  The move loses
	// nothing, so the image as received can be rebuilt by moving each line
	// back.  AlignPPM is AlignSlant as a line-rate error.
	//
	// Aligned marks a PNG that went through alignImage, even if it was not
	// moved; without it the PNG is as received (an older sidecar, or
	// -no-align).  MeasuredPPM is this chart's own slant measurement, which
	// feeds the per-frequency consensus; absent when it had no usable line.
	// Phasing is the decoder's phasing outcome, phasingOK or phasingBad, or
	// absent when phasing never completed.
	Aligned     bool     `json:"aligned,omitempty"`
	AlignShift  int      `json:"align_shift,omitempty"`
	AlignSlant  float64  `json:"align_slant,omitempty"`
	AlignPPM    float64  `json:"align_ppm,omitempty"`
	MeasuredPPM *float64 `json:"measured_ppm,omitempty"`
	Phasing     string   `json:"phasing,omitempty"`

	// Quality is how much of the picture is chart rather than noise, 0 to 1,
	// and QualityClass the class it falls in (garbage, partial or good); see
	// quality.go.  QualityVersion is the version of the scoring rules that
	// gave them, absent for version 1.  Images saved before scoring existed,
	// or scored under older rules, are scored again in the background at
	// startup.
	Quality        *float64 `json:"quality,omitempty"`
	QualityClass   string   `json:"quality_class,omitempty"`
	QualityVersion int      `json:"quality_version,omitempty"`
}

// ---------------------------------------------------------------------------
// imageStore — thread-safe in-memory list of completed images
// ---------------------------------------------------------------------------

type imageStore struct {
	mu        sync.RWMutex
	records   []*imageRecord // newest first
	byID      map[string]*imageRecord
	deleted   map[string]struct{} // IDs removed by cleanup; prevents re-insertion on restart
	hub       *sseHub             // for broadcasting delete events from cleanup workers
	outputDir string
	align     bool            // apply slant and margin correction (align.go) on save
	slants    *slantConsensus // per-frequency slant, see align.go
}

func newImageStore(outputDir string, hub *sseHub) *imageStore {
	s := &imageStore{
		byID:      make(map[string]*imageRecord),
		deleted:   make(map[string]struct{}),
		hub:       hub,
		outputDir: outputDir,
		slants:    newSlantConsensus(),
	}
	s.loadExisting()
	return s
}

// seedSlants fills the slant consensus from the most recent saved images on
// each frequency, so a restart does not lose the calibration.  Aligned
// images contribute the measurement in their sidecar.  Older images have
// none, but their PNG is as received, so it is measured; that is about half
// a second per image, hence the cap and the caller running it in the
// background.
func (s *imageStore) seedSlants() {
	s.mu.RLock()
	byFreq := make(map[int][]*imageRecord)
	for _, r := range s.records { // newest first
		if len(byFreq[r.FreqHz]) < consensusKeep {
			byFreq[r.FreqHz] = append(byFreq[r.FreqHz], r)
		}
	}
	s.mu.RUnlock()

	for freq, recs := range byFreq {
		measured := 0
		for i := len(recs) - 1; i >= 0; i-- { // oldest first
			r := recs[i]
			if r.Aligned {
				if r.MeasuredPPM != nil {
					s.slants.add(freq, *r.MeasuredPPM)
				}
				continue
			}
			rows, err := readGrayRows(filepath.Join(s.outputDir, r.Filename))
			if err != nil {
				continue
			}
			if ppm, ok := measureSlant(rows); ok {
				s.slants.add(freq, ppm)
			}
			measured++
		}
		if ppm, ok := s.slants.get(freq); ok {
			log.Printf("[align] %d Hz: slant %.1f ppm from recent images (%d measured from PNG)", freq, ppm, measured)
		} else {
			log.Printf("[align] %d Hz: no slant consensus yet (%d measured from PNG)", freq, measured)
		}
	}
}

// readGrayRows decodes a greyscale PNG into rows of pixels.
func readGrayRows(path string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil, err
	}
	g, ok := img.(*image.Gray)
	if !ok {
		return nil, fmt.Errorf("%s: not greyscale", path)
	}
	w, h := g.Bounds().Dx(), g.Bounds().Dy()
	rows := make([][]byte, h)
	for y := range rows {
		rows[y] = append([]byte(nil), g.Pix[y*g.Stride:y*g.Stride+w]...)
	}
	return rows, nil
}

// loadExisting scans outputDir for *.json sidecar files and populates the store.
func (s *imageStore) loadExisting() {
	entries, err := os.ReadDir(s.outputDir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[imageStore] readdir %s: %v", s.outputDir, err)
		}
		return
	}
	var loaded []*imageRecord
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(s.outputDir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			log.Printf("[imageStore] read %s: %v", path, err)
			continue
		}
		if len(data) == 0 {
			log.Printf("[imageStore] skip empty sidecar %s", e.Name())
			continue
		}
		var rec imageRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			log.Printf("[imageStore] skip corrupt sidecar %s: %v", e.Name(), err)
			continue
		}
		// Sanitise any NaN/Inf SNR fields that may have been written by older
		// versions of the code before the NaN guard was added.
		rec.SNR.Sanitise()
		// Skip records that were deleted by a cleanup worker before restart.
		if _, wasDel := s.deleted[rec.ID]; wasDel {
			continue
		}
		// Verify the PNG still exists.
		if _, err := os.Stat(filepath.Join(s.outputDir, rec.Filename)); err != nil {
			continue
		}
		loaded = append(loaded, &rec)
	}
	// Sort newest first.
	sort.Slice(loaded, func(i, j int) bool {
		return loaded[i].SavedAt.After(loaded[j].SavedAt)
	})
	s.mu.Lock()
	for _, rec := range loaded {
		s.records = append(s.records, rec)
		s.byID[rec.ID] = rec
	}
	s.mu.Unlock()
	log.Printf("[imageStore] loaded %d existing images from %s", len(loaded), s.outputDir)
}

// add inserts a new record at the front (newest first).
func (s *imageStore) add(rec *imageRecord) {
	s.mu.Lock()
	s.records = append([]*imageRecord{rec}, s.records...)
	s.byID[rec.ID] = rec
	s.mu.Unlock()
}

// list returns a copy of all records (newest first), optionally filtered by
// label and by the lowest quality class to include ("" for all).  A record
// not yet scored is always included.
func (s *imageStore) list(label, minQuality string, limit, offset int) []*imageRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	minRank := 0
	if minQuality != "" {
		minRank = qualityRank(minQuality)
	}
	var out []*imageRecord
	for _, r := range s.records {
		if label != "" && r.Label != label {
			continue
		}
		if r.QualityClass != "" && qualityRank(r.QualityClass) < minRank {
			continue
		}
		out = append(out, r)
	}
	if offset >= len(out) {
		return nil
	}
	out = out[offset:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// get returns a record by ID.
func (s *imageStore) get(id string) (*imageRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.byID[id]
	return r, ok
}

// delete removes a record and its files from disk.
func (s *imageStore) delete(id string) error {
	s.mu.Lock()
	rec, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("record %s not found", id)
	}
	delete(s.byID, id)
	for i, r := range s.records {
		if r.ID == id {
			s.records = append(s.records[:i], s.records[i+1:]...)
			break
		}
	}
	s.mu.Unlock()

	// Remove files (best-effort).
	for _, name := range []string{rec.Filename, rec.ThumbFile, strings.TrimSuffix(rec.Filename, ".png") + ".json"} {
		if name == "" {
			continue
		}
		_ = os.Remove(filepath.Join(s.outputDir, name))
	}
	return nil
}

// ---------------------------------------------------------------------------
// saveImage — write PNG + thumbnail + JSON sidecar, then notify store + SSE
// ---------------------------------------------------------------------------

func saveImage(img *inProgressImage, store *imageStore, hub *sseHub) error {
	if len(img.rows) == 0 {
		return fmt.Errorf("no rows to save")
	}

	if err := os.MkdirAll(store.outputDir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", store.outputDir, err)
	}

	id := uuid.New().String()
	ts := time.Now()
	base := fmt.Sprintf("%s_%s", ts.UTC().Format("20060102_150405"), id[:8])

	width := len(img.rows[0])
	height := len(img.rows)

	var al alignResult
	if store.align {
		al = alignImage(img.rows, img.freqHz, img.phasing == phasingOK, store.slants)
		measured := "none"
		if al.measuredPPM != nil {
			measured = fmt.Sprintf("%.1f ppm", *al.measuredPPM)
		}
		log.Printf("[saveImage] align %s: slant %.1f ppm (this chart: %s), shift %d px, phasing %q",
			img.label, al.ppm, measured, al.shift, img.phasing)
	}

	quality := chartQuality(img.rows)
	log.Printf("[saveImage] quality %s: %.2f (%s)", img.label, quality, qualityClass(quality))

	// Build grayscale PNG.
	gray := image.NewGray(image.Rect(0, 0, width, height))
	for y, row := range img.rows {
		for x, px := range row {
			if x < width {
				gray.SetGray(x, y, color.Gray{Y: px})
			}
		}
	}

	pngName := base + ".png"
	pngPath := filepath.Join(store.outputDir, pngName)
	f, err := os.Create(pngPath)
	if err != nil {
		return fmt.Errorf("create png: %w", err)
	}
	if err := png.Encode(f, gray); err != nil {
		f.Close()
		return fmt.Errorf("encode png: %w", err)
	}
	f.Close()

	// Build thumbnail (max 400 px wide, proportional height).
	thumbName := base + "_thumb.png"
	thumbPath := filepath.Join(store.outputDir, thumbName)
	if err := saveThumbnail(gray, thumbPath, 400); err != nil {
		log.Printf("[saveImage] thumbnail: %v", err)
		thumbName = "" // non-fatal
	}

	rec := &imageRecord{
		ID:           id,
		Label:        img.label,
		FreqHz:       img.freqHz,
		AudioMode:    img.audioMode,
		StartedAt:    img.startedAt,
		SavedAt:      ts,
		Lines:        height,
		Width:        width,
		Filename:     pngName,
		ThumbFile:    thumbName,
		SNR:          img.snr,
		ImageHeight:  height,
		LinesDecoded: height,
		// Stamp the scale the SNR figures are on, so the cleanup worker never
		// has to infer it. See imageRecord.AudioProtocol.
		AudioProtocol:  pcmv4.ProtocolVersion,
		Aligned:        store.align,
		AlignShift:     al.shift,
		AlignSlant:     al.slant,
		AlignPPM:       al.ppm,
		MeasuredPPM:    al.measuredPPM,
		Phasing:        img.phasing,
		Quality:        &quality,
		QualityClass:   qualityClass(quality),
		QualityVersion: qualityVersion,
	}

	if err := writeSidecar(filepath.Join(store.outputDir, base+".json"), rec); err != nil {
		log.Printf("[saveImage] %v", err)
	}

	store.add(rec)
	log.Printf("[saveImage] saved %s (%dx%d)", pngName, width, height)

	// Notify SSE clients.
	hub.broadcast(sseEvent{
		Event: "new_image",
		Data:  rec,
	})

	return nil
}

// writeSidecar writes rec's JSON sidecar atomically: marshal → temp file →
// rename, so a mid-write kill never leaves a zero-byte or truncated sidecar.
func writeSidecar(jsonPath string, rec *imageRecord) error {
	jdata, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json: %w", err)
	}
	tmpPath := jsonPath + ".tmp"
	if err := os.WriteFile(tmpPath, jdata, 0o644); err != nil {
		return fmt.Errorf("write json tmp: %w", err)
	}
	if err := os.Rename(tmpPath, jsonPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename json: %w", err)
	}
	return nil
}

// rescoreStale scores the quality of saved images that have no score yet
// (saved before scoring existed) or one from older scoring rules, and
// rewrites their sidecars.  It reads every such
// PNG, so the caller runs it in the background.  Records are replaced rather
// than changed, since the API may be encoding the old ones meanwhile.
func (s *imageStore) rescoreStale() {
	s.mu.RLock()
	var todo []*imageRecord
	for _, r := range s.records {
		if r.Quality == nil || r.QualityVersion < qualityVersion {
			todo = append(todo, r)
		}
	}
	s.mu.RUnlock()
	if len(todo) == 0 {
		return
	}

	counts := map[string]int{}
	for _, old := range todo {
		rows, err := readGrayRows(filepath.Join(s.outputDir, old.Filename))
		if err != nil {
			continue
		}
		q := chartQuality(rows)
		rec := *old
		rec.Quality = &q
		rec.QualityClass = qualityClass(q)
		rec.QualityVersion = qualityVersion

		s.mu.Lock()
		cur, live := s.byID[rec.ID]
		live = live && cur == old
		if live {
			s.byID[rec.ID] = &rec
			for i, r := range s.records {
				if r == old {
					s.records[i] = &rec
					break
				}
			}
		}
		s.mu.Unlock()
		if !live {
			continue // deleted meanwhile; do not write its sidecar back
		}
		counts[rec.QualityClass]++

		jsonPath := filepath.Join(s.outputDir, strings.TrimSuffix(rec.Filename, ".png")+".json")
		if err := writeSidecar(jsonPath, &rec); err != nil {
			log.Printf("[quality] %s: %v", rec.Filename, err)
		}
	}
	log.Printf("[quality] scored %d saved images: %d good, %d partly readable, %d garbage",
		counts[qualityClassGood]+counts[qualityClassPartial]+counts[qualityClassGarbage], counts[qualityClassGood], counts[qualityClassPartial], counts[qualityClassGarbage])
}

// saveThumbnail writes a downscaled grayscale PNG.
func saveThumbnail(src *image.Gray, path string, maxWidth int) error {
	srcW := src.Bounds().Dx()
	srcH := src.Bounds().Dy()
	if srcW == 0 || srcH == 0 {
		return fmt.Errorf("empty source image")
	}

	dstW := srcW
	dstH := srcH
	if dstW > maxWidth {
		dstH = dstH * maxWidth / dstW
		dstW = maxWidth
	}

	thumb := image.NewGray(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		for x := 0; x < dstW; x++ {
			srcX := x * srcW / dstW
			srcY := y * srcH / dstH
			thumb.SetGray(x, y, src.GrayAt(srcX, srcY))
		}
	}

	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return png.Encode(f, thumb)
}

// encodePixelsB64 base64-encodes a raw pixel row for SSE transport.
func encodePixelsB64(pixels []byte) string {
	return base64.StdEncoding.EncodeToString(pixels)
}

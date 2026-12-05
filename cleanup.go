package main

// ---------------------------------------------------------------------------
// Background cleanup workers
//
// Two independent goroutines run every 5 minutes and delete images from
// disk, their thumbnails, and their JSON sidecars:
//
//   startGarbageCleanup  — removes images classed as garbage (quality.go)
//                          once they are older than the configured age.
//                          Controlled by CLEANUP_GARBAGE_DAYS (default 7).
//
//   startAgeCleanup      — removes ALL images regardless of quality once
//                          they are older than the configured age.  Acts as
//                          a general-purpose retention limit.
//                          Controlled by CLEANUP_ALL_DAYS (default 30).
//
// Setting either variable to 0 disables that worker entirely.
//
// Two earlier workers were removed in favour of the garbage one.  One deleted
// images under 1140 lines, which took short real charts with it; the other
// deleted images averaging under 5.3 dB SNR, which on one instance condemned
// ten charts worth keeping (five of them good) along with ten of garbage: the
// average includes the noise before a chart begins, so a clean chart can read
// 2.4 dB.  Their CLEANUP_PARTIAL_DAYS and CLEANUP_SNR_DAYS settings are now
// ignored.
// ---------------------------------------------------------------------------

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const cleanupInterval = 5 * time.Minute

// startGarbageCleanup runs a ticker every 5 minutes and deletes images classed
// as garbage once they are older than keepDays.  Images not yet scored are
// left alone.  keepDays == 0 disables the worker.
func startGarbageCleanup(store *imageStore, outputDir string, keepDays int) {
	if keepDays <= 0 {
		return
	}
	log.Printf("cleanup: garbage worker started (delete garbage images after %d day(s), check every 5 min)", keepDays)
	go func() {
		ticker := time.NewTicker(cleanupInterval)
		defer ticker.Stop()
		for range ticker.C {
			runGarbageCleanup(store, outputDir, keepDays)
		}
	}()
}

// runGarbageCleanup performs one pass of the garbage cleanup.
func runGarbageCleanup(store *imageStore, outputDir string, keepDays int) {
	cutoff := time.Now().Add(-time.Duration(keepDays) * 24 * time.Hour)

	store.mu.RLock()
	var candidates []*imageRecord
	for _, r := range store.records {
		if r.SavedAt.Before(cutoff) && r.QualityClass == qualityClassGarbage {
			candidates = append(candidates, r)
		}
	}
	store.mu.RUnlock()

	if len(candidates) == 0 {
		return
	}
	log.Printf("cleanup: garbage pass — %d image(s) older than %d day(s)", len(candidates), keepDays)
	for _, rec := range candidates {
		q := 0.0
		if rec.Quality != nil {
			q = *rec.Quality
		}
		deleteRecordFiles(store, outputDir, rec, fmt.Sprintf("garbage, quality %.2f", q))
	}
}

// startAgeCleanup runs a ticker every 5 minutes and deletes ALL images that
// are older than keepDays, regardless of quality.  This acts as a general
// retention limit — useful for keeping disk usage bounded on long-running
// deployments.
// keepDays == 0 disables the worker.
func startAgeCleanup(store *imageStore, outputDir string, keepDays int) {
	if keepDays <= 0 {
		return
	}
	log.Printf("cleanup: age worker started (delete all images after %d day(s), check every 5 min)", keepDays)
	go func() {
		ticker := time.NewTicker(cleanupInterval)
		defer ticker.Stop()
		for range ticker.C {
			runAgeCleanup(store, outputDir, keepDays)
		}
	}()
}

// runAgeCleanup performs one pass of the age-based cleanup.
func runAgeCleanup(store *imageStore, outputDir string, keepDays int) {
	cutoff := time.Now().Add(-time.Duration(keepDays) * 24 * time.Hour)

	store.mu.RLock()
	var candidates []*imageRecord
	for _, r := range store.records {
		if r.SavedAt.Before(cutoff) {
			candidates = append(candidates, r)
		}
	}
	store.mu.RUnlock()

	if len(candidates) == 0 {
		return
	}
	log.Printf("cleanup: age pass — %d image(s) older than %d day(s)", len(candidates), keepDays)
	for _, rec := range candidates {
		deleteRecordFiles(store, outputDir, rec, fmt.Sprintf("older than %d days", keepDays))
	}
}

// deleteRecordFiles removes the image, thumbnail, and JSON sidecar for rec
// from disk, then removes it from the in-memory store and broadcasts a delete
// SSE event so all open browser tabs update immediately.
// reason is a short string used only for the log line.
func deleteRecordFiles(store *imageStore, outputDir string, rec *imageRecord, reason string) {
	id := rec.ID

	// Claim the record before touching disk.  The garbage and age workers
	// run concurrently and pick candidates from separate snapshots, so the same
	// record can be selected by both (an old garbage image is also "older than
	// N days"), and the DELETE handler can race them too.  Whoever removes it from the store first owns the deletion;
	// everyone else skips it.  Mark it deleted so loadExisting() on restart
	// cannot re-insert it.
	store.mu.Lock()
	if _, ok := store.byID[id]; !ok {
		store.mu.Unlock()
		return
	}
	store.deleted[id] = struct{}{}
	delete(store.byID, id)
	filtered := make([]*imageRecord, 0, len(store.records))
	for _, r := range store.records {
		if r.ID != id {
			filtered = append(filtered, r)
		}
	}
	store.records = filtered
	store.mu.Unlock()

	// Remove image and thumbnail files.
	for _, name := range []string{rec.Filename, rec.ThumbFile} {
		if name == "" {
			continue
		}
		p := filepath.Join(outputDir, name)
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Printf("cleanup: remove %s: %v", p, err)
		}
	}

	// Remove the JSON sidecar — try the base-name-derived path first, then
	// fall back to a directory scan (same strategy as the DELETE HTTP handler).
	sidecarRemoved := false
	if rec.Filename != "" {
		base := strings.TrimSuffix(rec.Filename, filepath.Ext(rec.Filename))
		candidate := filepath.Join(outputDir, base+".json")
		if err := os.Remove(candidate); err == nil {
			sidecarRemoved = true
		}
	}
	if !sidecarRemoved {
		if entries, err := os.ReadDir(outputDir); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					continue
				}
				p := filepath.Join(outputDir, e.Name())
				data, err := os.ReadFile(p)
				if err != nil {
					continue
				}
				var tmp struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(data, &tmp) == nil && tmp.ID == id {
					os.Remove(p) //nolint:errcheck
					break
				}
			}
		}
	}

	// Broadcast a delete SSE event so every open browser tab removes the card.
	store.hub.broadcast(sseEvent{
		Event: "image_deleted",
		Data:  map[string]string{"id": id},
	})

	log.Printf("cleanup: deleted %s (%s)", id, reason)
}

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"
)

// ingestFIFO copies the camera MPEG-PS into the Save ring and demuxes HEVC
// with gomedia for Live fMP4. No ffmpeg on this path. It returns the number
// of bytes read from the FIFO so the caller can tell whether the camera ever
// produced media during the run.

func ingestFIFO(ctx context.Context) int64 {
	live.reset()
	f, err := os.OpenFile(fifoPath(), os.O_RDONLY, 0)
	if err != nil {
		log.Printf("streamer: fifo: %v", err)
		return 0
	}
	defer f.Close()

	demuxer := newLiveDemuxer()
	buf := make([]byte, 32<<10)
	var total int64
	for {
		if ctx.Err() != nil {
			live.flush()
			return total
		}
		n, err := f.Read(buf)
		if n > 0 {
			total += int64(n)
			rawRingPush(buf[:n])
			feedPS(&demuxer, buf[:n])
		}
		if err != nil {
			live.flush()
			return total
		}
	}
}

// runOnce runs one pipeline attempt and returns its error plus whether the
// run started but ended without any media, in which case the next attempt
// should use the short wake-phase backoff.
func (s *Streamer) runOnce(ctx context.Context, email, password, serial, region string) (error, bool) {
	if err := s.ensureHold(email, password, serial, region); err != nil {
		s.resetNoMediaRuns() // a session/login failure is not a failed camera wake
		return fmt.Errorf("session: %w", err), false
	}
	rawRingClear()

	s.mu.Lock()
	hold := s.hold
	holdIn := s.holdIn
	holdOK := holdIn != nil && s.holdSerial == serial
	if !holdOK {
		s.noMediaRuns = 0 // a session problem, not a failed camera wake
		s.mu.Unlock()
		return fmt.Errorf("session: hold not ready for %s", serial), false
	}
	s.running = true
	s.restarts++
	s.startedAt = time.Now()
	if ctx.Err() == nil {
		s.lastError = ""
	}
	run := s.restarts
	s.mu.Unlock()

	if err := kickHoldStream(holdIn); err != nil {
		s.resetNoMediaRuns() // a session problem, not a failed camera wake
		return fmt.Errorf("session kick: %w", err), false
	}
	log.Printf("streamer: started (run #%d)", run)
	t0 := time.Now()

	done := make(chan struct{})
	var ingested int64
	go func() {
		defer close(done)
		ingested = ingestFIFO(ctx)
	}()
	go func(run int, t0 time.Time) {
		if waitForMedia(20 * time.Second) {
			log.Printf("streamer: first media after %s (run #%d)", time.Since(t0).Round(10*time.Millisecond), run)
		}
		deadline := time.Now().Add(25 * time.Second)
		for {
			if liveReady() {
				log.Printf("streamer: hevc ready after %s (run #%d)",
					time.Since(t0).Round(10*time.Millisecond), run)
				return
			}
			if !time.Now().Before(deadline) || !streamer.Status().Active() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}(run, t0)

	select {
	case <-ctx.Done():
		signalHold(hold)
		<-done
		s.noteRunEnd(run, t0, ingested, nil)
		return nil, false
	case <-done:
		signalHold(hold)
		if ctx.Err() != nil {
			s.noteRunEnd(run, t0, ingested, nil)
			return nil, false
		}
		err := fmt.Errorf("pipeline exited")
		return err, s.noteRunEnd(run, t0, ingested, err)
	}
}

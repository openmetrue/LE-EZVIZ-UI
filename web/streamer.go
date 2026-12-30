package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"
)

var idleTimeout = 10 * time.Second

const (
	restartBackoff      = 15 * time.Second
	noMediaWatchdog     = 20 * time.Second
	staleMediaWatchdog  = 12 * time.Second
	maxNoMediaWatchdogs = 3
	reholdBackoff       = 25 * time.Second
	// Wake-phase retries: a battery camera may need several tries to wake
	// up. While runs keep ending without a single media byte, retry after a
	// short backoff instead of the full restart backoff.
	wakeRetryBackoff = 4 * time.Second
	wakeRetryRuns    = 2 // consecutive no-media runs that get the short backoff
)

type Streamer struct {
	mu             sync.Mutex
	running        bool
	starting       bool
	lastError      string
	restartReason  string
	restarts       int
	startedAt      time.Time
	lastTouch      time.Time
	cancel         context.CancelFunc
	hold           *exec.Cmd
	holdIn         io.WriteCloser
	holdSerial     string
	noMediaStrikes int
	reholdUntil    time.Time
	noMediaRuns    int    // consecutive runs that ended without first media
	cancelReason   string // first cancellation reason of the current run
	endEpisode     string // why the current wake episode ended; empty while live
}

func NewStreamer() *Streamer { return &Streamer{} }

func (s *Streamer) Touch() {
	s.mu.Lock()
	s.lastTouch = time.Now()
	s.mu.Unlock()
	s.maybeStart()
}

func (s *Streamer) Kick() {
	s.mu.Lock()
	s.cancelRunLocked("kick") // marks the episode as ended
	s.killHoldLocked()
	s.noMediaStrikes = 0
	s.reholdUntil = time.Time{}
	s.restartReason = "kick"
	s.mu.Unlock()
}

// cancelRunLocked cancels the current run and remembers why, first reason
// wins. Reasons that end the wake episode (kick/idle/rehold_backoff) also
// set the sticky endEpisode mark, independently of the first-wins reason:
// noteRunEnd uses that mark to keep a run winding down from being counted
// against the next episode's retry budget. maybeStart consumes the mark for
// every new run; a new run cannot start before the cancelled one finished
// noteRunEnd, so a run reads the marks left by its own cancellations.
// Caller holds s.mu.
func (s *Streamer) cancelRunLocked(reason string) {
	if s.cancelReason == "" {
		s.cancelReason = reason
	}
	if episodeEndCancel(reason) && s.endEpisode == "" {
		s.endEpisode = reason
	}
	if s.cancel != nil {
		s.cancel()
	}
}

// episodeEndCancel reports whether a cancellation reason ends the wake
// episode on purpose (the camera is given a rest) instead of marking a
// failed wake attempt.
func episodeEndCancel(why string) bool {
	switch why {
	case "kick", "idle", "rehold_backoff":
		return true
	}
	return false
}

func alwaysOn() bool {
	return strings.EqualFold(strings.TrimSpace(cfgCopy().StreamMode), "always")
}

func streamMode() string {
	if alwaysOn() {
		return "always"
	}
	return "on_demand"
}

// wantedLocked reports whether the pipeline should run. Caller holds s.mu.
func (s *Streamer) wantedLocked() bool {
	if !s.configured() {
		return false
	}
	if !s.reholdUntil.IsZero() && time.Now().Before(s.reholdUntil) {
		return false
	}
	if alwaysOn() {
		return true
	}
	if liveViewers() > 0 {
		return true
	}
	return !s.lastTouch.IsZero() && time.Since(s.lastTouch) < idleTimeout
}

func (s *Streamer) maybeStart() {
	if !s.configured() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running || s.starting || !s.wantedLocked() {
		return
	}
	s.starting = true
	s.lastError = ""
	if s.endEpisode != "" {
		// The previous wake episode ended (idle/rehold/kick); this new
		// episode starts with a full retry budget. The dying run of the
		// previous episode has already finished noteRunEnd: maybeStart only
		// gets here after the previous runWithBackoff cleared running and
		// starting at its very end.
		s.noMediaRuns = 0
		s.endEpisode = ""
	}
	s.cancelReason = "" // every run gets fresh cancellation marks
	email, password, serial, region := s.creds()
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go s.runWithBackoff(ctx, email, password, serial, region)
}

func (s *Streamer) configured() bool {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return hasEzvizCreds(cfg) && activeSerial(cfg) != ""
}

func (s *Streamer) creds() (email, password, serial, region string) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	return cfg.Email, cfg.Password, activeSerial(cfg), cfg.Region
}

func bridgeLogEnabled() bool {
	return cfgCopy().BridgeLog
}

type StreamStatus struct {
	Running       bool
	Starting      bool
	LastError     string
	RestartReason string
	Restarts      int
	StartedAt     time.Time
}

func (st StreamStatus) Active() bool { return st.Running || st.Starting }

func (s *Streamer) Status() StreamStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return StreamStatus{
		Running:       s.running,
		Starting:      s.starting,
		LastError:     s.lastError,
		RestartReason: s.restartReason,
		Restarts:      s.restarts,
		StartedAt:     s.startedAt,
	}
}

func (s *Streamer) supervise() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if s.configured() {
			email, password, serial, region := s.creds()
			if err := s.ensureHold(email, password, serial, region); err != nil {
				log.Printf("streamer: session: %v", err)
			}
		}
		s.maybeStart()
		s.mu.Lock()
		desired := s.wantedLocked()
		switch {
		case !desired && (s.running || s.starting) && s.cancel != nil:
			if !s.reholdUntil.IsZero() && time.Now().Before(s.reholdUntil) {
				log.Printf("streamer: rehold backoff until %s", s.reholdUntil.Format(time.RFC3339))
				s.cancelRunLocked("rehold_backoff")
			} else {
				log.Printf("streamer: idle %s, stopping so the camera can sleep", idleTimeout)
				s.restartReason = "idle"
				// cancelRunLocked marks the episode as ended; the retry
				// budget resets when the next episode starts (maybeStart).
				s.cancelRunLocked("idle")
			}
		case desired && s.running && s.cancel != nil:
			age := time.Since(s.startedAt)
			if age >= noMediaWatchdog && !rawRingFresh(noMediaWatchdog) {
				s.noMediaStrikes++
				log.Printf("streamer: watchdog — no media after 20s (strike %d/%d), restarting pipeline",
					s.noMediaStrikes, maxNoMediaWatchdogs)
				s.restartReason = "no_media"
				if s.noMediaStrikes >= maxNoMediaWatchdogs {
					log.Printf("streamer: too many empty pipelines — rehold backoff %s", reholdBackoff)
					s.killHoldLocked()
					s.reholdUntil = time.Now().Add(reholdBackoff)
					s.noMediaStrikes = 0
					s.restartReason = "rehold_backoff"
					// Marks the episode as ended; the retry budget resets
					// when the next episode starts (maybeStart).
					s.cancelRunLocked("rehold_backoff")
				} else {
					s.cancelRunLocked("no_media")
				}
			} else if age >= 60*time.Second && !rawRingFresh(staleMediaWatchdog) {
				log.Printf("streamer: watchdog — media stale for 12s, restarting pipeline")
				s.restartReason = "stale_media"
				s.cancelRunLocked("stale_media")
			} else if rawRingFresh(staleMediaWatchdog) {
				s.noMediaStrikes = 0
			}
		}
		s.mu.Unlock()
	}
}

func (s *Streamer) runWithBackoff(ctx context.Context, email, password, serial, region string) {
	err, wakeRetry := s.runOnce(ctx, email, password, serial, region)
	if ctx.Err() == nil {
		s.mu.Lock()
		if err != nil {
			s.lastError = err.Error()
			if s.restartReason == "" {
				s.restartReason = "pipeline_error"
			}
		}
		wait := restartBackoff
		if wakeRetry {
			wait = wakeRetryBackoff
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	s.mu.Lock()
	s.running = false
	s.starting = false
	s.mu.Unlock()
}

// noteRunEnd records how a started run ended. Runs that read no bytes from
// the FIFO advance the consecutive-no-media counter used for the short
// wake-phase retries and are reported once to journald (duration, bytes read,
// what stopped the run); runs that read media reset the counter. While the
// wake episode has ended on purpose (sticky endEpisode mark from an
// idle/rehold/kick cancellation), a run winding down without media is
// reported with the episode reason but is not counted: maybeStart gives the
// next episode a full retry budget. It returns whether the next attempt
// should use the short wake-phase backoff.
func (s *Streamer) noteRunEnd(run int, t0 time.Time, fifoBytes int64, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fifoBytes > 0 {
		s.noMediaRuns = 0
		return false
	}
	dur := time.Since(t0).Round(100 * time.Millisecond)
	if s.endEpisode != "" {
		log.Printf("streamer: run #%d ended with no media after %s — %d B read from fifo (%s)",
			run, dur, fifoBytes, s.endEpisode)
		return false
	}
	s.noMediaRuns++
	wakeRetry := s.noMediaRuns <= wakeRetryRuns
	reason := s.cancelReason
	if err != nil {
		reason = err.Error()
	}
	if reason == "" {
		reason = s.restartReason
	}
	if reason == "" {
		reason = "cancelled"
	}
	detail := fmt.Sprintf("%d no-media run(s) in a row", s.noMediaRuns)
	switch {
	case err != nil && wakeRetry:
		detail += fmt.Sprintf(", wake retry in %s", wakeRetryBackoff)
	case err != nil:
		detail += fmt.Sprintf(", restart backoff %s", restartBackoff)
	}
	log.Printf("streamer: run #%d ended with no media after %s — %d B read from fifo (%s); %s",
		run, dur, fifoBytes, reason, detail)
	return wakeRetry
}

// resetNoMediaRuns clears the consecutive-no-media counter for outcomes that
// are not failed camera wakes, such as session/login errors.
func (s *Streamer) resetNoMediaRuns() {
	s.mu.Lock()
	s.noMediaRuns = 0
	s.mu.Unlock()
}

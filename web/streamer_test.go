package main

import (
	"errors"
	"testing"
	"time"
)

func TestWantedAlwaysOn(t *testing.T) {
	orig := cfg
	t.Cleanup(func() {
		cfgMu.Lock()
		cfg = orig
		cfgMu.Unlock()
	})
	cfgMu.Lock()
	cfg.Email, cfg.Password, cfg.Region, cfg.ActiveSerial, cfg.Serial = "a", "b", "Russia", "c", "c"
	cfg.StreamMode = "always"
	cfgMu.Unlock()
	s := NewStreamer()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.wantedLocked() {
		t.Fatal("always-on should be wanted without lastTouch")
	}
	cfgMu.Lock()
	cfg.StreamMode = "on_demand"
	cfgMu.Unlock()
	if s.wantedLocked() {
		t.Fatal("on-demand without lastTouch should not be wanted")
	}
	s.lastTouch = time.Now()
	if !s.wantedLocked() {
		t.Fatal("on-demand with fresh lastTouch should be wanted")
	}
}

func TestOnDemandExpiresAfterIdle(t *testing.T) {
	orig := cfg
	t.Cleanup(func() {
		cfgMu.Lock()
		cfg = orig
		cfgMu.Unlock()
	})
	cfgMu.Lock()
	cfg.Email, cfg.Password, cfg.Region, cfg.ActiveSerial, cfg.Serial = "a", "b", "Russia", "c", "c"
	cfg.StreamMode = "on_demand"
	cfgMu.Unlock()
	s := NewStreamer()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastTouch = time.Now().Add(-idleTimeout - time.Second)
	if s.wantedLocked() {
		t.Fatal("on-demand should not be wanted after idle timeout")
	}
}

func TestKickDoesNotCountAsViewer(t *testing.T) {
	s := NewStreamer()
	s.Kick()
	if !s.lastTouch.IsZero() {
		t.Fatal("Kick should not create a viewer")
	}
}

func TestReholdBackoffBlocksWanted(t *testing.T) {
	orig := cfg
	t.Cleanup(func() {
		cfgMu.Lock()
		cfg = orig
		cfgMu.Unlock()
	})
	cfgMu.Lock()
	cfg.Email, cfg.Password, cfg.Region, cfg.ActiveSerial, cfg.Serial = "a", "b", "Russia", "c", "c"
	cfg.StreamMode = "always"
	cfgMu.Unlock()
	s := NewStreamer()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reholdUntil = time.Now().Add(time.Minute)
	if s.wantedLocked() {
		t.Fatal("wanted must be false during rehold backoff")
	}
	s.reholdUntil = time.Now().Add(-time.Second)
	if !s.wantedLocked() {
		t.Fatal("wanted should resume after rehold backoff")
	}
}

func TestKickSetsRestartReason(t *testing.T) {
	s := NewStreamer()
	s.Kick()
	st := s.Status()
	if st.RestartReason != "kick" {
		t.Fatalf("restart reason=%q", st.RestartReason)
	}
}

func TestWakeRetryCounterAndBackoff(t *testing.T) {
	s := NewStreamer()
	t0 := time.Now()
	errBoom := errors.New("pipeline exited")

	// The first consecutive no-media runs get the short wake-phase backoff.
	if !s.noteRunEnd(1, t0, 0, errBoom) {
		t.Fatal("1st no-media run should ask for the wake retry backoff")
	}
	if !s.noteRunEnd(2, t0, 0, errBoom) {
		t.Fatal("2nd no-media run should ask for the wake retry backoff")
	}
	// Once the fast attempts are used up, fall back to the regular backoff.
	if s.noteRunEnd(3, t0, 0, errBoom) {
		t.Fatal("3rd no-media run should fall back to the regular restart backoff")
	}
	// A run that read media resets the counter.
	if s.noteRunEnd(4, t0, 4096, nil) {
		t.Fatal("a run with media must not ask for the wake retry")
	}
	if s.noMediaRuns != 0 {
		t.Fatalf("noMediaRuns=%d after a media run, want 0", s.noMediaRuns)
	}
	// Fast retries are available again after the reset.
	if !s.noteRunEnd(5, t0, 0, errBoom) {
		t.Fatal("no-media run after a reset should ask for the wake retry backoff")
	}
	// Kick ends the wake episode; the retry budget resets when the next
	// episode starts (maybeStart consumes the episode-end mark).
	s.Kick()
	s.mu.Lock()
	ended := s.endEpisode
	s.mu.Unlock()
	if ended != "kick" {
		t.Fatalf("Kick should mark the episode as ended, got %q", ended)
	}
}

// TestEpisodeEndCancelKeepsRetryBudget catches the off-by-one where a run
// cancelled while the wake episode was ending re-counted itself in
// noteRunEnd, stealing fast retries from the next episode. It simulates the
// cancel sites (cancelRunLocked, which sets the sticky episode-end mark)
// followed by the late noteRunEnd of the dying run.
func TestEpisodeEndCancelKeepsRetryBudget(t *testing.T) {
	t0 := time.Now()
	errBoom := errors.New("pipeline exited")

	for _, why := range []string{"idle", "rehold_backoff", "kick"} {
		s := NewStreamer()
		// What the cancel site does: mark the episode as ended and cancel.
		s.mu.Lock()
		s.cancelRunLocked(why)
		s.mu.Unlock()

		// The dying run reaches noteRunEnd afterwards: it must neither
		// count itself nor ask for the wake retry.
		if s.noteRunEnd(7, t0, 0, nil) {
			t.Fatalf("%s-cancelled run must not ask for the wake retry", why)
		}
		s.mu.Lock()
		got := s.noMediaRuns
		ended := s.endEpisode
		s.mu.Unlock()
		if got != 0 {
			t.Fatalf("%s: noMediaRuns=%d after the cancelled run, want 0", why, got)
		}
		if ended != why {
			t.Fatalf("%s: endEpisode=%q, want the mark set", why, ended)
		}
	}

	// The next wake episode gets the full budget: two fast retries, then
	// the regular restart backoff.
	s := NewStreamer()
	if !s.noteRunEnd(1, t0, 0, errBoom) {
		t.Fatal("1st no-media run of a new episode should get the wake retry")
	}
	if !s.noteRunEnd(2, t0, 0, errBoom) {
		t.Fatal("2nd no-media run of a new episode should get the wake retry")
	}
	if s.noteRunEnd(3, t0, 0, errBoom) {
		t.Fatal("3rd no-media run should fall back to the regular restart backoff")
	}

	// A watchdog kill without an ended episode is still a failed wake and
	// must keep counting.
	s = NewStreamer()
	s.mu.Lock()
	s.cancelRunLocked("no_media")
	s.mu.Unlock()
	if !s.noteRunEnd(4, t0, 0, nil) {
		t.Fatal("a no_media-killed run should count and get the wake retry")
	}
	s.mu.Lock()
	got := s.noMediaRuns
	s.mu.Unlock()
	if got != 1 {
		t.Fatalf("noMediaRuns=%d after a no_media kill, want 1", got)
	}
}

// TestNoMediaKillDuringEpisodeEndKeepsBudget covers the residual corner:
// the no-media watchdog kill records the first-wins cancellation reason
// "no_media", but the wake episode ends (viewer leaves) before the killed
// run reaches noteRunEnd. The sticky episode-end mark — not the
// cancellation reason — must keep that run out of the next episode's budget.
func TestNoMediaKillDuringEpisodeEndKeepsBudget(t *testing.T) {
	t0 := time.Now()
	errBoom := errors.New("pipeline exited")

	s := NewStreamer()
	s.mu.Lock()
	s.cancelRunLocked("no_media") // watchdog strike kills the run
	s.cancelRunLocked("idle")     // viewer leaves while the run drains
	reason := s.cancelReason
	ended := s.endEpisode
	s.mu.Unlock()
	if reason != "no_media" {
		t.Fatalf("cancelReason=%q, want no_media (first reason wins)", reason)
	}
	if ended != "idle" {
		t.Fatalf("endEpisode=%q, want idle", ended)
	}

	// The late noteRunEnd must not count the run against the next episode.
	if s.noteRunEnd(5, t0, 0, nil) {
		t.Fatal("a run winding down during an episode end must not ask for the wake retry")
	}
	s.mu.Lock()
	if s.noMediaRuns != 0 {
		s.mu.Unlock()
		t.Fatalf("noMediaRuns=%d, want 0", s.noMediaRuns)
	}
	// What maybeStart does for the next episode: consume the mark, start
	// with a full budget and fresh cancellation marks.
	s.noMediaRuns = 0
	s.endEpisode = ""
	s.cancelReason = ""
	s.mu.Unlock()

	// The new episode gets two fast retries, then the regular backoff.
	if !s.noteRunEnd(6, t0, 0, errBoom) {
		t.Fatal("1st no-media run of a new episode should get the wake retry")
	}
	if !s.noteRunEnd(7, t0, 0, errBoom) {
		t.Fatal("2nd no-media run of a new episode should get the wake retry")
	}
	if s.noteRunEnd(8, t0, 0, errBoom) {
		t.Fatal("3rd no-media run should fall back to the regular restart backoff")
	}
}

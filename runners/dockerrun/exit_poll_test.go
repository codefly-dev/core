package dockerrun

import (
	"testing"
	"time"
)

// A command that is already finished is noticed at once, not at the end of a
// first full second; a command that keeps running is asked about once a
// second, as it was with a fixed tick.
func TestExitPollAsksSoonThenBacksOffToOnceASecond(t *testing.T) {
	poll := newExitPoll()
	defer poll.stop()

	select {
	case <-poll.due():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("the first inspection was not due within half a second")
	}

	var delays []time.Duration
	for range 12 {
		poll.next()
		delays = append(delays, poll.delay)
	}
	for i := 1; i < len(delays); i++ {
		if delays[i] < delays[i-1] {
			t.Fatalf("the interval shrank: %v", delays)
		}
	}
	if last := delays[len(delays)-1]; last != exitPollMax {
		t.Fatalf("the interval settled at %v, want %v", last, exitPollMax)
	}
	// Reaching the steady interval costs little: a long exec is not polled
	// noticeably more often than once a second.
	extra := 0
	for _, delay := range delays {
		if delay < exitPollMax {
			extra++
		}
	}
	if extra > 8 {
		t.Fatalf("%d inspections before the steady interval is a busy loop: %v", extra, delays)
	}
}

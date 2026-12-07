package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestProgressNilIsSilent(t *testing.T) {
	var p *progress = newProgress(&bytes.Buffer{}) // not a terminal
	if p != nil {
		t.Fatal("want nil progress for a non-terminal writer")
	}
	p.update("Checking items", 1, 2) // must not panic
	p.clear()
}

func TestProgressDrawsAfterDelayAndClears(t *testing.T) {
	var buf bytes.Buffer
	clock := time.Unix(0, 0)
	p := &progress{w: &buf, started: clock, now: func() time.Time { return clock }}
	p.update("Reading past sessions", 0, 0)
	if buf.Len() != 0 {
		t.Fatalf("drew before the delay: %q", buf.String())
	}
	clock = clock.Add(time.Second)
	p.update("Checking items", 3, 10)
	if got := buf.String(); !strings.Contains(got, "dustpan: Checking items (3/10)…") || !strings.HasPrefix(got, "\r\033[K") {
		t.Fatalf("got %q", got)
	}
	n := buf.Len()
	p.update("Checking items", 4, 10) // same stage within the interval: no redraw
	if buf.Len() != n {
		t.Fatal("redrew within the interval")
	}
	p.update("Checking for secrets", 1, 5) // new stage: drawn at once
	if !strings.Contains(buf.String(), "Checking for secrets (1/5)") {
		t.Fatal("stage change not drawn")
	}
	p.clear()
	if !strings.HasSuffix(buf.String(), "\r\033[K") {
		t.Fatal("not cleared")
	}
}

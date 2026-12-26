package main

import (
	"strings"
	"testing"

	"github.com/oglenyaboss/aux-player/internal/stage"
)

// A fresh gathering that completes clears its gathering line and stop
// entry on its own.
func TestNewStreamSettleEdgeSceneComplete(t *testing.T) {
	langEN(t)
	s := newScene(false, false, "")
	s.m.SetSize(160, 45)
	s.m.JumpPlay(demoTracks(), 0, 0)
	s.onAction(stage.NewStream{Text: "test"})
	for range 40 {
		s.m.Step(0.5)
		if !s.emit {
			break
		}
	}
	if s.emit {
		t.Fatal("the fake agent never completed")
	}
	if frame := stripANSI(s.m.View()); strings.Contains(frame, "gathering a new stream") {
		t.Fatalf("the gathering line survived completion:\n%s", frame)
	}
	s.m.Key("ctrl+k", "")
	if frame := stripANSI(s.m.View()); strings.Contains(frame, "stop gathering") {
		t.Fatalf("the stop entry is still offered after completion:\n%s", frame)
	}
}

// Stopping a fresh gathering in the demo host clears the gathering line
// and its stop entry.
func TestNewStreamSettleSceneStop(t *testing.T) {
	langEN(t)
	s := newScene(false, false, "")
	s.m.SetSize(160, 45)
	s.m.JumpPlay(demoTracks(), 0, 0)
	s.onAction(stage.NewStream{Text: "test"})
	s.onAction(stage.StopGathering{})
	for range 20 {
		s.m.Step(0.05)
	}
	if s.emit {
		t.Fatal("the fake agent is still emitting after the stop")
	}
	if frame := stripANSI(s.m.View()); strings.Contains(frame, "gathering a new stream") {
		t.Fatalf("the gathering line survived the stop:\n%s", frame)
	}
	s.m.Key("ctrl+k", "")
	if frame := stripANSI(s.m.View()); strings.Contains(frame, "stop gathering") {
		t.Fatalf("the stop entry is still offered after the stop:\n%s", frame)
	}
}

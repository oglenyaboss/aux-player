package stage

import (
	"testing"
)

// F16: without a queue cursor the player action list offers up/down but no
// row actions; with one it offers play/remove/drop for that row.
func TestLiveQueueEntriesMatchCursorState(t *testing.T) {
	m, _ := frameKeysPlayer(t, false)
	keys := map[string]bool{}
	for _, e := range m.frameEntries() {
		keys[e.key] = true
	}
	if !keys["up"] || !keys["down"] {
		t.Fatalf("entries without cursor = %v, want up and down offered", keys)
	}
	for _, k := range []string{"enter", "d", "esc"} {
		if keys[k] {
			t.Errorf("entries without cursor offer %q", k)
		}
	}
	m.Key("down", "")
	keys = map[string]bool{}
	for _, e := range m.frameEntries() {
		keys[e.key] = true
	}
	for _, k := range []string{"up", "down", "enter", "d", "esc"} {
		if !keys[k] {
			t.Errorf("entries with cursor missing %q (have %v)", k, keys)
		}
	}
}

// A short queue replacing a long one must not leave prev pointing past its end.
func TestLiveQueueShrinkAfterSetQueueRenders(t *testing.T) {
	m, _ := frameKeysPlayer(t, false)
	m.JumpPlay(threeTracks(), 2, 0)
	m.SetQueue([]Track{{Artist: "Solo", Title: "Only", Dur: 90}}, 0)
	frame := m.View()
	if frame == "" {
		t.Fatal("empty frame after shrink")
	}
	if m.prev < 0 || m.prev >= len(m.queue) {
		t.Fatalf("prev = %d with queue len %d", m.prev, len(m.queue))
	}
}

// F11: while lyrics cover the queue, d does not remove the hidden cursor row.
func TestLiveQueueRemoveInactiveUnderLyrics(t *testing.T) {
	m, r := frameKeysPlayer(t, false)
	m.Key("down", "")
	m.Key("t", "")
	if !m.LyricsOpen() {
		t.Fatalf("lyrics did not open")
	}
	m.Key("d", "")
	if got := recorded[QueueRemove](r); len(got) != 0 {
		t.Fatalf("QueueRemove sent under lyrics: %v", got)
	}
	if len(m.queue) != 3 {
		t.Fatalf("queue len = %d, want 3 untouched", len(m.queue))
	}
}

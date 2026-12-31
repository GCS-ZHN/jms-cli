package console

import (
	"bytes"
	"sync"
	"testing"
)

func feedTracker(t *testing.T, chunks ...string) *terminalModeTracker {
	t.Helper()
	tracker := &terminalModeTracker{}
	for _, chunk := range chunks {
		tracker.feed([]byte(chunk))
	}
	return tracker
}

func TestTerminalModeTrackerSequences(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  keyModes
	}{
		{name: "empty", input: "", want: keyModes{}},
		{name: "decckm set", input: "\x1b[?1h", want: keyModes{ApplicationCursorKeys: true}},
		{name: "decckm reset", input: "\x1b[?1h\x1b[?1l", want: keyModes{}},
		{name: "decckm combined params", input: "\x1b[?25;1h", want: keyModes{ApplicationCursorKeys: true}},
		{name: "decckm first param", input: "\x1b[?1;25h", want: keyModes{ApplicationCursorKeys: true}},
		{name: "decckm combined reset", input: "\x1b[?1h\x1b[?1;25l", want: keyModes{}},
		{name: "unrelated private mode", input: "\x1b[?25h\x1b[?25l", want: keyModes{}},
		{name: "deckpam", input: "\x1b=", want: keyModes{ApplicationKeypad: true}},
		{name: "deckpnm", input: "\x1b=\x1b>", want: keyModes{}},
		{name: "both modes", input: "\x1b[?1h\x1b=", want: keyModes{ApplicationCursorKeys: true, ApplicationKeypad: true}},
		{name: "decstr resets both", input: "\x1b[?1h\x1b=\x1b[!p", want: keyModes{}},
		{name: "ris resets both", input: "\x1b[?1h\x1b=\x1bc", want: keyModes{}},
		{name: "decstr with parameter is not decstr", input: "\x1b[?1h\x1b=\x1b[1!p", want: keyModes{ApplicationCursorKeys: true, ApplicationKeypad: true}},
		{name: "mode query does not change state", input: "\x1b[?1h\x1b[?1;2$p", want: keyModes{ApplicationCursorKeys: true}},
		{name: "mode query after reset", input: "\x1b[?1l\x1b[?1;2$p", want: keyModes{}},
		{name: "plain text with mode-like content", input: "hello [?1h = >", want: keyModes{}},
		{name: "charset designation is not keypad mode", input: "\x1b(0\x1b#8", want: keyModes{}},
		{name: "decstr then set again", input: "\x1b[?1h\x1b=\x1b[!p\x1b[?1h", want: keyModes{ApplicationCursorKeys: true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := feedTracker(t, tc.input).current(); got != tc.want {
				t.Fatalf("modes after %q = %+v, want %+v", tc.input, got, tc.want)
			}
		})
	}
}

func TestTerminalModeTrackerSequencesSplitEveryBoundary(t *testing.T) {
	// Setting DECCKM must not take effect until the final byte arrives.
	setSeq := "\x1b[?1h"
	for split := 1; split < len(setSeq); split++ {
		tracker := &terminalModeTracker{}
		tracker.feed([]byte(setSeq[:split]))
		if tracker.current().ApplicationCursorKeys {
			t.Fatalf("DECCKM set early after %q", setSeq[:split])
		}
		tracker.feed([]byte(setSeq[split:]))
		if !tracker.current().ApplicationCursorKeys {
			t.Fatalf("DECCKM not set after feeding split %q | %q", setSeq[:split], setSeq[split:])
		}
	}

	// DECSTR must reset both modes only after its final byte arrives.
	resetSeq := "\x1b[!p"
	for split := 1; split < len(resetSeq); split++ {
		tracker := feedTracker(t, "\x1b[?1h\x1b=")
		tracker.feed([]byte(resetSeq[:split]))
		wantBefore := keyModes{ApplicationCursorKeys: true, ApplicationKeypad: true}
		if tracker.current() != wantBefore {
			t.Fatalf("DECSTR reset early after %q: %+v", resetSeq[:split], tracker.current())
		}
		tracker.feed([]byte(resetSeq[split:]))
		if tracker.current() != (keyModes{}) {
			t.Fatalf("DECSTR not applied after split %q | %q: %+v", resetSeq[:split], resetSeq[split:], tracker.current())
		}
	}

	// Byte-by-byte feeding recognizes every mode sequence.
	for _, seq := range []string{"\x1b[?1h", "\x1b[?1l", "\x1b=", "\x1b>", "\x1b[!p", "\x1bc"} {
		tracker := &terminalModeTracker{}
		for i := 0; i < len(seq); i++ {
			tracker.feed([]byte{seq[i]})
		}
		if seq == "\x1b[?1h" && !tracker.current().ApplicationCursorKeys {
			t.Fatalf("byte-by-byte %q did not set DECCKM", seq)
		}
		if seq == "\x1b=" && !tracker.current().ApplicationKeypad {
			t.Fatalf("byte-by-byte %q did not set DECKPAM", seq)
		}
	}
}

func TestTerminalModeTrackerIgnoresStringPayloads(t *testing.T) {
	payloads := []struct {
		name    string
		payload string
	}{
		{name: "osc bel with embedded modes", payload: "\x1b]0;\x1b[?1h\x1b=\x07"},
		{name: "osc st", payload: "\x1b]0;title\x1b\\"},
		{name: "osc st with embedded modes", payload: "\x1b]0;\x1b[?1h\x1b=\x1b\\"},
		{name: "osc esc not st then bel", payload: "\x1b]0;a\x1bXb\x07"},
		{name: "dcs st with embedded modes", payload: "\x1bPq#0;2;0;0;0\x1b[?1h\x1b=\x1b\\"},
		{name: "dcs bel does not terminate", payload: "\x1bPfoo\x07\x1b[?1h\x1b=\x1b\\"},
		{name: "apc st", payload: "\x1b_payload\x1b[?1h\x1b=\x1b\\"},
		{name: "pm st", payload: "\x1b^payload\x1b[?1h\x1b=\x1b\\"},
		{name: "sos st", payload: "\x1bXpayload\x1b[?1h\x1b=\x1b\\"},
	}
	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			tracker := feedTracker(t, tc.payload)
			if got := tracker.current(); got != (keyModes{}) {
				t.Fatalf("modes after %q = %+v, want none", tc.payload, got)
			}
			// The parser must be back in ground state after the terminator.
			tracker.feed([]byte("\x1b[?1h\x1b="))
			want := keyModes{ApplicationCursorKeys: true, ApplicationKeypad: true}
			if got := tracker.current(); got != want {
				t.Fatalf("modes after real sequences following %q = %+v, want %+v", tc.payload, got, want)
			}
		})
	}
}

func TestTerminalModeTrackerStringAcrossWrites(t *testing.T) {
	tracker := &terminalModeTracker{}
	tracker.feed([]byte("\x1b]0;title \x1b[?1h"))
	if tracker.current() != (keyModes{}) {
		t.Fatalf("unterminated OSC payload changed modes: %+v", tracker.current())
	}
	tracker.feed([]byte("\x07"))
	if tracker.current() != (keyModes{}) {
		t.Fatalf("OSC terminator changed modes: %+v", tracker.current())
	}
	tracker.feed([]byte("\x1b[?1h"))
	if !tracker.current().ApplicationCursorKeys {
		t.Fatal("DECCKM after OSC was not tracked")
	}

	// An OSC terminated by ST split between ESC and the backslash.
	tracker = &terminalModeTracker{}
	tracker.feed([]byte("\x1b]0;title\x1b"))
	tracker.feed([]byte("\\"))
	tracker.feed([]byte("\x1b[?1h"))
	if !tracker.current().ApplicationCursorKeys {
		t.Fatal("DECCKM after split ST-terminated OSC was not tracked")
	}
}

func TestTerminalModeTrackerDrivesKeyEncoding(t *testing.T) {
	tracker := &terminalModeTracker{}

	translate := func(key keyInput) string {
		return translateKeys(t, []keyInput{key}, tracker.current())
	}
	up := keyDown(vkUp, 0)
	num5 := keyDown(vkNumPad0+5, '5')

	if got := translate(up); got != "\x1b[A" {
		t.Fatalf("initial up = %q, want CSI up", got)
	}
	tracker.feed([]byte("\x1b[?1h"))
	if got := translate(up); got != "\x1bOA" {
		t.Fatalf("application-mode up = %q, want SS3 up", got)
	}
	if got := translate(keyState(vkUp, 0, keyShiftPressed)); got != "\x1b[1;2A" {
		t.Fatalf("application-mode shift+up = %q, want CSI 1;2A", got)
	}
	if got := translate(keyDown(vkHome, 0)); got != "\x1bOH" {
		t.Fatalf("application-mode home = %q, want SS3 home", got)
	}
	if got := translate(keyDown(vkEnd, 0)); got != "\x1bOF" {
		t.Fatalf("application-mode end = %q, want SS3 end", got)
	}
	tracker.feed([]byte("\x1b[?1l"))
	if got := translate(up); got != "\x1b[A" {
		t.Fatalf("after DECCKM reset up = %q, want CSI up", got)
	}

	if got := translate(num5); got != "5" {
		t.Fatalf("normal keypad 5 = %q, want 5", got)
	}
	tracker.feed([]byte("\x1b="))
	if got := translate(num5); got != "\x1bOu" {
		t.Fatalf("application keypad 5 = %q, want SS3 u", got)
	}
	tracker.feed([]byte("\x1b>"))
	if got := translate(num5); got != "5" {
		t.Fatalf("after DECKPNM keypad 5 = %q, want 5", got)
	}

	// DECSTR resets both cursor and keypad modes.
	tracker.feed([]byte("\x1b[?1h\x1b="))
	if got := translate(up); got != "\x1bOA" {
		t.Fatalf("pre-DECSTR up = %q, want SS3 up", got)
	}
	if got := translate(num5); got != "\x1bOu" {
		t.Fatalf("pre-DECSTR keypad 5 = %q, want SS3 u", got)
	}
	tracker.feed([]byte("\x1b[!p"))
	if got := translate(up); got != "\x1b[A" {
		t.Fatalf("post-DECSTR up = %q, want CSI up", got)
	}
	if got := translate(num5); got != "5" {
		t.Fatalf("post-DECSTR keypad 5 = %q, want 5", got)
	}
}

func TestModeTrackingWriterForwardsOutput(t *testing.T) {
	var out bytes.Buffer
	tracker := &terminalModeTracker{}
	w := modeTrackingWriter{tracker: tracker, w: &out}
	chunks := []string{"before \x1b[?1", "h and \x1b", "= after"}
	for _, chunk := range chunks {
		n, err := w.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v; want %d, nil", chunk, n, err, len(chunk))
		}
	}
	wantOutput := "before \x1b[?1h and \x1b= after"
	if out.String() != wantOutput {
		t.Fatalf("forwarded output = %q, want %q", out.String(), wantOutput)
	}
	wantModes := keyModes{ApplicationCursorKeys: true, ApplicationKeypad: true}
	if got := tracker.current(); got != wantModes {
		t.Fatalf("tracked modes = %+v, want %+v", got, wantModes)
	}
}

func TestTerminalModeTrackerConcurrentAccess(t *testing.T) {
	tracker := &terminalModeTracker{}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			tracker.feed([]byte("\x1b[?1h\x1b="))
			tracker.feed([]byte("\x1b[?1l\x1b>"))
		}
	}()
	var tr keyTranslator
	buf := make([]byte, 0, 64)
	for i := 0; i < 200; i++ {
		modes := tracker.current()
		buf = tr.appendKey(buf[:0], keyDown(vkUp, 0), modes)
		buf = tr.appendKey(buf[:0], keyDown(vkNumPad0+5, '5'), modes)
	}
	wg.Wait()
	tracker.feed([]byte("\x1b[?1h\x1b="))
	want := keyModes{ApplicationCursorKeys: true, ApplicationKeypad: true}
	if got := tracker.current(); got != want {
		t.Fatalf("final modes = %+v, want %+v", got, want)
	}
}

package console

import (
	"io"
	"sync"
)

// keyModes is the subset of remote terminal modes that changes how local key
// presses are encoded for the remote PTY.
type keyModes struct {
	// ApplicationCursorKeys is DECCKM (CSI ? 1 h): unmodified cursor keys and
	// Home/End send SS3 forms instead of CSI forms.
	ApplicationCursorKeys bool
	// ApplicationKeypad is DECKPAM (ESC =): unmodified numeric keypad keys send
	// SS3 forms.
	ApplicationKeypad bool
}

// terminalModeTracker watches the remote output byte stream for VT escape
// sequences that change key encoding: DECCKM (ESC [ ? 1 h / l), DECKPAM and
// DECKPNM (ESC = / ESC >), DECSTR (ESC [ ! p, which resets both modes) and RIS
// (ESC c, which also resets both). It parses enough of the VT stream grammar to
// recognize sequences split across writes and to ignore text inside OSC, DCS,
// APC, PM and SOS strings.
//
// The output copier calls feed from one goroutine while the input loop calls
// current from another, so access is serialized by mu.
type terminalModeTracker struct {
	mu     sync.Mutex
	parser modeParser
	modes  keyModes
}

// feed consumes remote output bytes.
func (t *terminalModeTracker) feed(data []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.parser.feed(data, &t.modes)
}

// current returns the modes requested by the remote output seen so far.
func (t *terminalModeTracker) current() keyModes {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.modes
}

// modeTrackingWriter feeds remote output into tracker before forwarding it
// unchanged to the console, so input translation sees the current modes.
type modeTrackingWriter struct {
	tracker *terminalModeTracker
	w       io.Writer
}

func (w modeTrackingWriter) Write(p []byte) (int, error) {
	w.tracker.feed(p)
	return w.w.Write(p)
}

// modeParserState is a reduced VT parser state machine. It is only concerned
// with mode-changing sequences, so printable output merges into the ground
// state.
type modeParserState uint8

const (
	modeGround modeParserState = iota
	modeEscape
	modeEscapeIntermediate
	modeCSIEntry
	modeCSIParam
	modeCSIIntermediate
	modeCSIIgnore
	modeOSC
	modeString // DCS, APC, PM and SOS strings
	modeOSCEscape
	modeStringEscape
)

// modeParser is the incremental parser behind terminalModeTracker. Its state
// carries across feed calls, so escape sequences split over several remote
// reads are still recognized.
type modeParser struct {
	state         modeParserState
	private       byte
	curParam      int
	hasMode1      bool
	hasParam      bool
	intermediates []byte
}

// feed parses data and applies recognized mode changes to modes.
func (p *modeParser) feed(data []byte, modes *keyModes) {
	for _, b := range data {
		p.parseByte(b, modes)
	}
}

func (p *modeParser) parseByte(b byte, modes *keyModes) {
	switch p.state {
	case modeGround:
		if b == 0x1b {
			p.state = modeEscape
		}
	case modeEscape:
		switch {
		case b == '[':
			p.state = modeCSIEntry
			p.private = 0
			p.curParam = 0
			p.hasMode1 = false
			p.hasParam = false
			p.intermediates = p.intermediates[:0]
		case b == ']':
			p.state = modeOSC
		case b == 'P' || b == '_' || b == '^' || b == 'X':
			p.state = modeString
		case b == '=':
			modes.ApplicationKeypad = true
			p.state = modeGround
		case b == '>':
			modes.ApplicationKeypad = false
			p.state = modeGround
		case b == 'c':
			// RIS resets the terminal, including both tracked modes.
			*modes = keyModes{}
			p.state = modeGround
		case b >= 0x20 && b <= 0x2f:
			p.state = modeEscapeIntermediate
		case b == 0x1b:
			p.state = modeEscape
		case b >= 0x30 && b <= 0x7e:
			p.state = modeGround
		case b < 0x20:
			// C0 controls execute without changing the escape state.
		default:
			p.state = modeGround
		}
	case modeEscapeIntermediate:
		switch {
		case b == 0x1b:
			p.state = modeEscape
		case b >= 0x20 && b <= 0x2f:
			// Stay in the intermediate state.
		case b >= 0x30 && b <= 0x7e:
			p.state = modeGround
		case b < 0x20:
			// C0 controls execute without changing the state.
		default:
			p.state = modeGround
		}
	case modeCSIEntry:
		switch {
		case b == '?' || b == '>' || b == '<' || b == '=':
			p.private = b
			p.state = modeCSIParam
		case b >= '0' && b <= '9':
			p.curParam = int(b - '0')
			p.hasParam = true
			p.state = modeCSIParam
		case b == ';':
			p.finishParam()
			p.hasParam = true
			p.state = modeCSIParam
		case b == ':':
			p.state = modeCSIIgnore
		case b >= 0x20 && b <= 0x2f:
			p.intermediates = append(p.intermediates, b)
			p.state = modeCSIIntermediate
		case b >= 0x40 && b <= 0x7e:
			p.finishCSI(b, modes)
			p.state = modeGround
		case b == 0x1b:
			p.state = modeEscape
		case b < 0x20:
			// C0 controls execute without changing the state.
		default:
			p.state = modeCSIIgnore
		}
	case modeCSIParam:
		switch {
		case b >= '0' && b <= '9':
			if p.curParam < 1_000_000 {
				p.curParam = p.curParam*10 + int(b-'0')
			}
			p.hasParam = true
		case b == ';':
			p.finishParam()
		case b == ':':
			p.state = modeCSIIgnore
		case b >= 0x20 && b <= 0x2f:
			p.intermediates = append(p.intermediates, b)
			p.state = modeCSIIntermediate
		case b >= 0x40 && b <= 0x7e:
			p.finishParam()
			p.finishCSI(b, modes)
			p.state = modeGround
		case b == 0x1b:
			p.state = modeEscape
		case b < 0x20:
			// C0 controls execute without changing the state.
		default:
			p.state = modeCSIIgnore
		}
	case modeCSIIntermediate:
		switch {
		case b >= 0x20 && b <= 0x2f:
			p.intermediates = append(p.intermediates, b)
		case b >= 0x40 && b <= 0x7e:
			p.finishCSI(b, modes)
			p.state = modeGround
		case b == 0x1b:
			p.state = modeEscape
		case b < 0x20:
			// C0 controls execute without changing the state.
		default:
			p.state = modeCSIIgnore
		}
	case modeCSIIgnore:
		switch {
		case b == 0x1b:
			p.state = modeEscape
		case b >= 0x40 && b <= 0x7e:
			p.state = modeGround
		}
	case modeOSC:
		switch b {
		case 0x07: // BEL terminates an OSC string.
			p.state = modeGround
		case 0x1b:
			p.state = modeOSCEscape
		}
	case modeOSCEscape:
		switch b {
		case '\\': // ST terminates the OSC string.
			p.state = modeGround
		case 0x07:
			p.state = modeGround
		case 0x1b:
			// Stay in the escape check.
		default:
			// Not ST: ignore the ESC and this byte as OSC payload instead of
			// interpreting an embedded escape sequence.
			p.state = modeOSC
		}
	case modeString: // DCS, APC, PM and SOS
		if b == 0x1b {
			p.state = modeStringEscape
		}
	case modeStringEscape:
		switch b {
		case '\\':
			p.state = modeGround
		case 0x1b:
			// Stay in the escape check.
		default:
			p.state = modeString
		}
	}
}

// finishParam records whether the current '?' private-mode parameter is the
// DECCKM mode number (1), then resets the accumulator.
func (p *modeParser) finishParam() {
	if p.private == '?' && p.curParam == 1 {
		p.hasMode1 = true
	}
	p.curParam = 0
}

// finishCSI applies a completed CSI sequence. Only private mode set/reset
// containing mode 1 (DECCKM) and DECSTR (! p) affect the tracked modes.
func (p *modeParser) finishCSI(final byte, modes *keyModes) {
	if p.private == '?' && len(p.intermediates) == 0 &&
		(final == 'h' || final == 'l') && p.hasMode1 {
		modes.ApplicationCursorKeys = final == 'h'
	}
	if p.private == 0 && final == 'p' &&
		!p.hasParam && len(p.intermediates) == 1 && p.intermediates[0] == '!' {
		// DECSTR soft terminal reset clears the cursor-key and keypad modes.
		*modes = keyModes{}
	}
}

package console

import (
	"bytes"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// Control-key state bits from the Win32 KEY_EVENT_RECORD. They are declared
// here rather than in the Windows-only file so the translation logic can be
// tested on every platform.
const (
	keyRightAltPressed  = 0x0001
	keyLeftAltPressed   = 0x0002
	keyRightCtrlPressed = 0x0004
	keyLeftCtrlPressed  = 0x0008
	keyShiftPressed     = 0x0010
	keyEnhancedKey      = 0x0100
)

// Virtual key codes used by the key translator.
const (
	vkBack      = 0x08
	vkTab       = 0x09
	vkReturn    = 0x0D
	vkEscape    = 0x1B
	vkSpace     = 0x20
	vkPrior     = 0x21
	vkNext      = 0x22
	vkEnd       = 0x23
	vkHome      = 0x24
	vkLeft      = 0x25
	vkUp        = 0x26
	vkRight     = 0x27
	vkDown      = 0x28
	vkInsert    = 0x2D
	vkDelete    = 0x2E
	vkNumPad0   = 0x60
	vkNumPad9   = vkNumPad0 + 9
	vkMultiply  = 0x6A
	vkAdd       = 0x6B
	vkSeparator = 0x6C
	vkSubtract  = 0x6D
	vkDecimal   = 0x6E
	vkDivide    = 0x6F
	vkF1        = 0x70
	vkF2        = 0x71
	vkF3        = 0x72
	vkF4        = 0x73
	vkF5        = 0x74
	vkF6        = 0x75
	vkF7        = 0x76
	vkF8        = 0x77
	vkF9        = 0x78
	vkF10       = 0x79
	vkF11       = 0x7A
	vkF12       = 0x7B
)

// keyInput is the platform-neutral subset of a Win32 KEY_EVENT_RECORD that
// the translator needs. The Windows relay decodes the console event record
// into this value; tests construct it directly.
type keyInput struct {
	KeyDown         bool
	RepeatCount     uint16
	VirtualKeyCode  uint16
	UnicodeChar     uint16
	ControlKeyState uint32
}

// keyTranslator converts console key events into the byte stream expected by
// an xterm-256color remote PTY. Its state consists of the first UTF-16 code
// unit of a surrogate pair and that event's repeat count; Windows may report
// the two halves of a supplementary character as separate key events.
type keyTranslator struct {
	pendingHigh       uint16
	pendingHighRepeat int
}

// appendKey appends the remote bytes for one console key event to dst and
// returns the extended slice. Key-up events, modifier-only keys and unhandled
// keys produce no bytes and leave a pending surrogate pair untouched.
// RepeatCount is honored for every translated key so held keys are not
// collapsed.
//
// Modes carries the remote terminal's current cursor-key and keypad modes:
// unmodified arrows/Home/End switch to SS3 forms in application cursor mode,
// and unmodified numeric keypad keys switch to SS3 forms in application keypad
// mode. Modified arrows and Home/End keep the CSI 1;modifier form regardless
// of mode. Function keys use SS3 for F1-F4 and CSI tilde forms for F5-F12,
// with xterm modifier parameters when Shift/Alt/Ctrl is held.
//
// Ctrl+C and other Ctrl+letter chords arrive as their ASCII control bytes
// because the relay disables ENABLE_PROCESSED_INPUT; they are forwarded
// unchanged. Alt acts as the terminal Meta prefix (ESC) for characters and
// for Backspace/Enter/Tab/Escape unless the combination is AltGr. The exit
// byte is applied separately by splitAtExitByte to the translated bytes so
// custom ExitByte values cover special keys too.
func (t *keyTranslator) appendKey(dst []byte, key keyInput, modes keyModes) []byte {
	if !key.KeyDown {
		return dst
	}
	repeat := int(key.RepeatCount)
	if repeat <= 0 {
		repeat = 1
	}
	alt := key.ControlKeyState&(keyLeftAltPressed|keyRightAltPressed) != 0
	ctrl := key.ControlKeyState&(keyLeftCtrlPressed|keyRightCtrlPressed) != 0
	shift := key.ControlKeyState&keyShiftPressed != 0
	// AltGr (Right Alt + Left Ctrl) produces printable characters on many
	// keyboard layouts; it is not the terminal Meta prefix. Treating it as
	// Meta would turn ordinary AltGr text into ESC-prefixed input.
	altGr := key.ControlKeyState&keyRightAltPressed != 0 &&
		key.ControlKeyState&keyLeftCtrlPressed != 0
	meta := alt && !altGr

	switch key.VirtualKeyCode {
	case vkBack:
		// The remote shell expects DEL (0x7f) for the Backspace key. Ctrl+H
		// has VirtualKeyCode 'H' and goes through the control-byte path below,
		// so it still sends BS (0x08).
		dst = t.flushPendingHigh(dst)
		for i := 0; i < repeat; i++ {
			if meta {
				dst = append(dst, 0x1b)
			}
			dst = append(dst, 0x7f)
		}
		return dst
	case vkTab:
		dst = t.flushPendingHigh(dst)
		if shift {
			return append(dst, repeatBytes([]byte("\x1b[Z"), repeat)...)
		}
		for i := 0; i < repeat; i++ {
			if meta {
				dst = append(dst, 0x1b)
			}
			dst = append(dst, '\t')
		}
		return dst
	case vkReturn:
		dst = t.flushPendingHigh(dst)
		// The numeric keypad's Enter key is an enhanced key with the same
		// virtual key code as the main Enter. In application keypad mode it
		// sends SS3 M; other combinations keep the normal carriage return.
		if modes.ApplicationKeypad && key.ControlKeyState&keyEnhancedKey != 0 &&
			!shift && !ctrl && !alt {
			return append(dst, repeatBytes([]byte{0x1b, 'O', 'M'}, repeat)...)
		}
		for i := 0; i < repeat; i++ {
			if meta {
				dst = append(dst, 0x1b)
			}
			dst = append(dst, '\r')
		}
		return dst
	case vkEscape:
		dst = t.flushPendingHigh(dst)
		for i := 0; i < repeat; i++ {
			if meta {
				dst = append(dst, 0x1b)
			}
			dst = append(dst, 0x1b)
		}
		return dst
	}
	if seq, ok := functionKeySequence(key, shift, alt, ctrl, repeat); ok {
		return append(t.flushPendingHigh(dst), seq...)
	}
	if seq, ok := navigationSequence(key, shift, alt, ctrl, modes.ApplicationCursorKeys, repeat); ok {
		return append(t.flushPendingHigh(dst), seq...)
	}
	if seq, ok := keypadSequence(key, modes.ApplicationKeypad, repeat); ok {
		return append(t.flushPendingHigh(dst), seq...)
	}

	if key.UnicodeChar == 0 {
		// Ctrl+Space is the traditional terminal NUL. Other keys without a
		// Unicode character (modifier keys, unsupported function keys, ...)
		// are ignored without disturbing a pending surrogate pair.
		if ctrl && key.VirtualKeyCode == vkSpace {
			dst = t.flushPendingHigh(dst)
			for i := 0; i < repeat; i++ {
				dst = append(dst, 0x00)
			}
		}
		return dst
	}

	r := rune(key.UnicodeChar)
	if isHighSurrogate(r) {
		// A new high surrogate cannot complete a previous one; emit the
		// unpaired code unit before storing the new pending high surrogate.
		dst = t.flushPendingHigh(dst)
		t.pendingHigh = key.UnicodeChar
		t.pendingHighRepeat = repeat
		return dst
	}
	if isLowSurrogate(r) {
		if t.pendingHigh == 0 {
			return appendRepeatedRune(dst, utf8.RuneError, repeat, meta)
		}
		r = utf16.DecodeRune(rune(t.pendingHigh), r)
		// A held surrogate-pair key can carry its repeat count on either the
		// high or the low code-unit event. Emit the larger count once: neither
		// event's repeats are dropped and the pair is never multiplied by both.
		count := repeat
		if t.pendingHighRepeat > count {
			count = t.pendingHighRepeat
		}
		t.pendingHigh = 0
		t.pendingHighRepeat = 0
		return appendRepeatedRune(dst, r, count, meta)
	}

	// A completed BMP character interrupts any pending surrogate pair.
	dst = t.flushPendingHigh(dst)
	if r < 0x20 || r == 0x7f {
		b := byte(r)
		for i := 0; i < repeat; i++ {
			if meta {
				dst = append(dst, 0x1b)
			}
			dst = append(dst, b)
		}
		return dst
	}
	return appendRepeatedRune(dst, r, repeat, meta)
}

// flushPendingHigh emits an unpaired pending high surrogate as U+FFFD repeated
// for the high event's repeat count and clears the pending state.
func (t *keyTranslator) flushPendingHigh(dst []byte) []byte {
	if t.pendingHigh == 0 {
		return dst
	}
	count := t.pendingHighRepeat
	if count <= 0 {
		count = 1
	}
	for i := 0; i < count; i++ {
		dst = utf8.AppendRune(dst, utf8.RuneError)
	}
	t.pendingHigh = 0
	t.pendingHighRepeat = 0
	return dst
}

// appendRepeatedRune appends r (prefixed with ESC when meta is set) count
// times.
func appendRepeatedRune(dst []byte, r rune, count int, meta bool) []byte {
	for i := 0; i < count; i++ {
		if meta {
			dst = append(dst, 0x1b)
		}
		dst = utf8.AppendRune(dst, r)
	}
	return dst
}

// splitAtExitByte applies the relay's local disconnect rule to translated key
// bytes, mirroring the Unix relay's raw-byte scan: bytes before the first
// exitByte are forwarded, and the exit byte and everything after it are
// dropped. It returns the bytes to forward and whether exit was requested.
func splitAtExitByte(data []byte, exitByte byte) ([]byte, bool) {
	i := bytes.IndexByte(data, exitByte)
	if i < 0 {
		return data, false
	}
	return data[:i], true
}

// xtermModifier returns the xterm modifier parameter for Shift/Alt/Ctrl.
func xtermModifier(shift, alt, ctrl bool) int {
	mod := 1
	if shift {
		mod += 1
	}
	if alt {
		mod += 2
	}
	if ctrl {
		mod += 4
	}
	return mod
}

// repeatBytes returns seq repeated count times.
func repeatBytes(seq []byte, count int) []byte {
	if count <= 1 {
		return seq
	}
	out := make([]byte, 0, len(seq)*count)
	for i := 0; i < count; i++ {
		out = append(out, seq...)
	}
	return out
}

// navigationSequence returns the xterm-256color escape sequence for an arrow
// or editing key, repeated repeat times. In application cursor mode,
// unmodified Up/Down/Right/Left/Home/End use SS3 forms; any modifier keeps the
// CSI 1;modifier form. Insert/Delete/PageUp/PageDown are unaffected by DECCKM.
func navigationSequence(
	key keyInput,
	shift, alt, ctrl, applicationCursor bool,
	repeat int,
) ([]byte, bool) {
	var final byte
	var tilde int
	switch key.VirtualKeyCode {
	case vkUp:
		final = 'A'
	case vkDown:
		final = 'B'
	case vkRight:
		final = 'C'
	case vkLeft:
		final = 'D'
	case vkHome:
		final = 'H'
	case vkEnd:
		final = 'F'
	case vkInsert:
		tilde = 2
	case vkDelete:
		tilde = 3
	case vkPrior:
		tilde = 5
	case vkNext:
		tilde = 6
	default:
		return nil, false
	}
	mod := xtermModifier(shift, alt, ctrl)
	var seq []byte
	switch {
	case tilde != 0:
		seq = append(seq, 0x1b, '[')
		seq = strconv.AppendInt(seq, int64(tilde), 10)
		if mod != 1 {
			seq = append(seq, ';')
			seq = strconv.AppendInt(seq, int64(mod), 10)
		}
		seq = append(seq, '~')
	case mod == 1 && applicationCursor:
		seq = append(seq, 0x1b, 'O', final)
	case mod == 1:
		seq = append(seq, 0x1b, '[', final)
	default:
		seq = append(seq, 0x1b, '[', '1', ';')
		seq = strconv.AppendInt(seq, int64(mod), 10)
		seq = append(seq, final)
	}
	return repeatBytes(seq, repeat), true
}

// functionKeySequence returns the xterm sequence for F1-F12, repeated repeat
// times. Unmodified F1-F4 use SS3 P/Q/R/S; F5-F12 and any modified function
// key use CSI forms with the xterm modifier parameter.
func functionKeySequence(key keyInput, shift, alt, ctrl bool, repeat int) ([]byte, bool) {
	var final byte
	var code int
	switch key.VirtualKeyCode {
	case vkF1:
		final = 'P'
	case vkF2:
		final = 'Q'
	case vkF3:
		final = 'R'
	case vkF4:
		final = 'S'
	case vkF5:
		code = 15
	case vkF6:
		code = 17
	case vkF7:
		code = 18
	case vkF8:
		code = 19
	case vkF9:
		code = 20
	case vkF10:
		code = 21
	case vkF11:
		code = 23
	case vkF12:
		code = 24
	default:
		return nil, false
	}
	mod := xtermModifier(shift, alt, ctrl)
	var seq []byte
	if final != 0 {
		if mod == 1 {
			seq = append(seq, 0x1b, 'O', final)
		} else {
			seq = append(seq, 0x1b, '[', '1', ';')
			seq = strconv.AppendInt(seq, int64(mod), 10)
			seq = append(seq, final)
		}
	} else {
		seq = append(seq, 0x1b, '[')
		seq = strconv.AppendInt(seq, int64(code), 10)
		if mod != 1 {
			seq = append(seq, ';')
			seq = strconv.AppendInt(seq, int64(mod), 10)
		}
		seq = append(seq, '~')
	}
	return repeatBytes(seq, repeat), true
}

// keypadSequence returns the SS3 form for an unmodified numeric keypad key
// when DECKPAM application keypad mode is active. Modified keypad keys fall
// through to normal character/control handling.
func keypadSequence(key keyInput, applicationKeypad bool, repeat int) ([]byte, bool) {
	if !applicationKeypad {
		return nil, false
	}
	const modifiers = keyShiftPressed | keyLeftAltPressed | keyRightAltPressed |
		keyLeftCtrlPressed | keyRightCtrlPressed
	if key.ControlKeyState&modifiers != 0 {
		return nil, false
	}
	var final byte
	switch {
	case key.VirtualKeyCode >= vkNumPad0 && key.VirtualKeyCode <= vkNumPad9:
		final = byte('p' + (key.VirtualKeyCode - vkNumPad0))
	case key.VirtualKeyCode == vkMultiply:
		final = 'j'
	case key.VirtualKeyCode == vkAdd:
		final = 'k'
	case key.VirtualKeyCode == vkSeparator:
		final = 'l'
	case key.VirtualKeyCode == vkSubtract:
		final = 'm'
	case key.VirtualKeyCode == vkDecimal:
		final = 'n'
	case key.VirtualKeyCode == vkDivide:
		final = 'o'
	default:
		return nil, false
	}
	return repeatBytes([]byte{0x1b, 'O', final}, repeat), true
}

func isHighSurrogate(r rune) bool {
	return r >= 0xD800 && r <= 0xDBFF
}

func isLowSurrogate(r rune) bool {
	return r >= 0xDC00 && r <= 0xDFFF
}

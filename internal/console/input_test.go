package console

import (
	"testing"
)

func keyDown(vk uint16, char uint16) keyInput {
	return keyInput{KeyDown: true, RepeatCount: 1, VirtualKeyCode: vk, UnicodeChar: char}
}

func keyRepeat(vk uint16, char uint16, repeat uint16) keyInput {
	return keyInput{KeyDown: true, RepeatCount: repeat, VirtualKeyCode: vk, UnicodeChar: char}
}

func keyState(vk uint16, char uint16, state uint32) keyInput {
	return keyInput{KeyDown: true, RepeatCount: 1, VirtualKeyCode: vk, UnicodeChar: char, ControlKeyState: state}
}

func translateKeys(t *testing.T, keys []keyInput, modes keyModes) string {
	t.Helper()
	var tr keyTranslator
	var got []byte
	for _, key := range keys {
		got = tr.appendKey(got, key, modes)
	}
	return string(got)
}

func TestKeyTranslatorPrintableAndUnicode(t *testing.T) {
	emojiHigh := uint16(0xD83D)
	emojiLow := uint16(0xDE00)
	emoji := "\U0001F600"

	tests := []struct {
		name string
		keys []keyInput
		want string
	}{
		{
			name: "ascii letter",
			keys: []keyInput{keyDown('A', 'a')},
			want: "a",
		},
		{
			name: "repeated character honored",
			keys: []keyInput{keyRepeat('A', 'a', 3)},
			want: "aaa",
		},
		{
			name: "zero repeat count treated as one",
			keys: []keyInput{keyRepeat('A', 'a', 0)},
			want: "a",
		},
		{
			name: "bmp unicode is utf8",
			keys: []keyInput{keyDown(0, '中')},
			want: "中",
		},
		{
			name: "surrogate pair across events",
			keys: []keyInput{keyDown(0, emojiHigh), keyDown(0, emojiLow)},
			want: emoji,
		},
		{
			name: "high surrogate broken by ascii",
			keys: []keyInput{keyDown(0, emojiHigh), keyDown('X', 'x')},
			want: "\uFFFDx",
		},
		{
			name: "consecutive high surrogates",
			keys: []keyInput{keyDown(0, emojiHigh), keyDown(0, emojiHigh), keyDown(0, emojiLow)},
			want: "\uFFFD" + emoji,
		},
		{
			name: "lone low surrogate",
			keys: []keyInput{keyDown(0, emojiLow)},
			want: "\uFFFD",
		},
		{
			name: "pending high surrogate flushed by special key",
			keys: []keyInput{keyDown(0, emojiHigh), keyDown(vkUp, 0)},
			want: "\uFFFD\x1b[A",
		},
		{
			name: "key up ignored",
			keys: []keyInput{{KeyDown: false, RepeatCount: 1, VirtualKeyCode: 'A', UnicodeChar: 'a'}},
			want: "",
		},
		{
			name: "modifier only ignored",
			keys: []keyInput{keyState(0x10, 0, keyShiftPressed)},
			want: "",
		},
		{
			name: "ctrl space is nul",
			keys: []keyInput{keyState(vkSpace, 0, keyLeftCtrlPressed)},
			want: "\x00",
		},
		{
			name: "surrogate repeat carried by high event",
			keys: []keyInput{keyRepeat(0, emojiHigh, 2), keyRepeat(0, emojiLow, 1)},
			want: emoji + emoji,
		},
		{
			name: "surrogate repeat carried by low event",
			keys: []keyInput{keyRepeat(0, emojiHigh, 1), keyRepeat(0, emojiLow, 2)},
			want: emoji + emoji,
		},
		{
			name: "surrogate repeat on both events not multiplied",
			keys: []keyInput{keyRepeat(0, emojiHigh, 2), keyRepeat(0, emojiLow, 2)},
			want: emoji + emoji,
		},
		{
			name: "modifier only between surrogate halves",
			keys: []keyInput{
				keyRepeat(0, emojiHigh, 2),
				keyState(0x10, 0, keyShiftPressed), // VK_SHIFT
				keyRepeat(0, emojiLow, 1),
			},
			want: emoji + emoji,
		},
		{
			name: "key up between surrogate halves",
			keys: []keyInput{
				keyDown(0, emojiHigh),
				{KeyDown: false, RepeatCount: 1, VirtualKeyCode: 0, UnicodeChar: emojiLow},
				keyDown(0, emojiLow),
			},
			want: emoji,
		},
		{
			name: "unsupported key between surrogate halves",
			keys: []keyInput{
				keyDown(0, emojiHigh),
				keyDown(0x7C, 0), // F13, unhandled and produces no output
				keyDown(0, emojiLow),
			},
			want: emoji,
		},
		{
			name: "high surrogate repeats flushed by ascii",
			keys: []keyInput{keyRepeat(0, emojiHigh, 2), keyDown('X', 'x')},
			want: "\uFFFD\uFFFDx",
		},
		{
			name: "high surrogate repeats flushed by special key",
			keys: []keyInput{keyRepeat(0, emojiHigh, 2), keyDown(vkUp, 0)},
			want: "\uFFFD\uFFFD\x1b[A",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateKeys(t, tc.keys, keyModes{}); got != tc.want {
				t.Fatalf("translated = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeyTranslatorControlAndSpecialKeys(t *testing.T) {
	tests := []struct {
		name string
		key  keyInput
		want string
	}{
		{name: "enter", key: keyDown(vkReturn, '\r'), want: "\r"},
		{name: "backspace is del", key: keyDown(vkBack, 0x08), want: "\x7f"},
		{name: "ctrl h stays bs", key: keyState('H', 0x08, keyLeftCtrlPressed), want: "\x08"},
		{name: "tab", key: keyDown(vkTab, '\t'), want: "\t"},
		{name: "shift tab is backtab", key: keyState(vkTab, '\t', keyShiftPressed), want: "\x1b[Z"},
		{name: "escape", key: keyDown(vkEscape, 0x1b), want: "\x1b"},
		{name: "ctrl c forwarded", key: keyState('C', 0x03, keyLeftCtrlPressed), want: "\x03"},
		{name: "ctrl a", key: keyState('A', 0x01, keyLeftCtrlPressed), want: "\x01"},
		{name: "ctrl z", key: keyState('Z', 0x1a, keyLeftCtrlPressed), want: "\x1a"},
		{name: "ctrl lf", key: keyState('J', '\n', keyLeftCtrlPressed), want: "\n"},
		{name: "repeat backspace", key: keyRepeat(vkBack, 0x08, 3), want: "\x7f\x7f\x7f"},
		{name: "repeat enter", key: keyRepeat(vkReturn, '\r', 2), want: "\r\r"},
		{
			name: "repeat shift tab",
			key: keyInput{
				KeyDown: true, RepeatCount: 2, VirtualKeyCode: vkTab, UnicodeChar: '\t',
				ControlKeyState: keyShiftPressed,
			},
			want: "\x1b[Z\x1b[Z",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateKeys(t, []keyInput{tc.key}, keyModes{}); got != tc.want {
				t.Fatalf("translated = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeyTranslatorNavigationKeys(t *testing.T) {
	app := keyModes{ApplicationCursorKeys: true}
	tests := []struct {
		name  string
		key   keyInput
		modes keyModes
		want  string
	}{
		{name: "up", key: keyDown(vkUp, 0), want: "\x1b[A"},
		{name: "down", key: keyDown(vkDown, 0), want: "\x1b[B"},
		{name: "right", key: keyDown(vkRight, 0), want: "\x1b[C"},
		{name: "left", key: keyDown(vkLeft, 0), want: "\x1b[D"},
		{name: "home", key: keyDown(vkHome, 0), want: "\x1b[H"},
		{name: "end", key: keyDown(vkEnd, 0), want: "\x1b[F"},
		{name: "insert", key: keyDown(vkInsert, 0), want: "\x1b[2~"},
		{name: "delete", key: keyDown(vkDelete, 0), want: "\x1b[3~"},
		{name: "page up", key: keyDown(vkPrior, 0), want: "\x1b[5~"},
		{name: "page down", key: keyDown(vkNext, 0), want: "\x1b[6~"},
		{name: "shift right", key: keyState(vkRight, 0, keyShiftPressed), want: "\x1b[1;2C"},
		{name: "alt up", key: keyState(vkUp, 0, keyLeftAltPressed), want: "\x1b[1;3A"},
		{name: "ctrl left", key: keyState(vkLeft, 0, keyLeftCtrlPressed), want: "\x1b[1;5D"},
		{name: "ctrl alt home", key: keyState(vkHome, 0, keyLeftCtrlPressed|keyLeftAltPressed), want: "\x1b[1;7H"},
		{name: "shift page up", key: keyState(vkPrior, 0, keyShiftPressed), want: "\x1b[5;2~"},
		{name: "ctrl delete", key: keyState(vkDelete, 0, keyLeftCtrlPressed), want: "\x1b[3;5~"},
		{name: "repeat up", key: keyRepeat(vkUp, 0, 3), want: "\x1b[A\x1b[A\x1b[A"},
		{name: "app up", key: keyDown(vkUp, 0), modes: app, want: "\x1bOA"},
		{name: "app down", key: keyDown(vkDown, 0), modes: app, want: "\x1bOB"},
		{name: "app right", key: keyDown(vkRight, 0), modes: app, want: "\x1bOC"},
		{name: "app left", key: keyDown(vkLeft, 0), modes: app, want: "\x1bOD"},
		{name: "app home", key: keyDown(vkHome, 0), modes: app, want: "\x1bOH"},
		{name: "app end", key: keyDown(vkEnd, 0), modes: app, want: "\x1bOF"},
		{name: "app shift right stays csi", key: keyState(vkRight, 0, keyShiftPressed), modes: app, want: "\x1b[1;2C"},
		{name: "app alt up stays csi", key: keyState(vkUp, 0, keyLeftAltPressed), modes: app, want: "\x1b[1;3A"},
		{name: "app ctrl left stays csi", key: keyState(vkLeft, 0, keyLeftCtrlPressed), modes: app, want: "\x1b[1;5D"},
		{name: "app ctrl alt home stays csi", key: keyState(vkHome, 0, keyLeftCtrlPressed|keyLeftAltPressed), modes: app, want: "\x1b[1;7H"},
		{name: "app delete unchanged", key: keyDown(vkDelete, 0), modes: app, want: "\x1b[3~"},
		{name: "app shift page down unchanged", key: keyState(vkNext, 0, keyShiftPressed), modes: app, want: "\x1b[6;2~"},
		{name: "app repeat up", key: keyRepeat(vkUp, 0, 3), modes: app, want: "\x1bOA\x1bOA\x1bOA"},
		{name: "app cursor plus keypad only affects cursor", key: keyDown(vkUp, 0), modes: keyModes{ApplicationCursorKeys: true, ApplicationKeypad: true}, want: "\x1bOA"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateKeys(t, []keyInput{tc.key}, tc.modes); got != tc.want {
				t.Fatalf("translated = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeyTranslatorFunctionKeys(t *testing.T) {
	tests := []struct {
		name  string
		key   keyInput
		modes keyModes
		want  string
	}{
		{name: "f1", key: keyDown(vkF1, 0), want: "\x1bOP"},
		{name: "f2", key: keyDown(vkF2, 0), want: "\x1bOQ"},
		{name: "f3", key: keyDown(vkF3, 0), want: "\x1bOR"},
		{name: "f4", key: keyDown(vkF4, 0), want: "\x1bOS"},
		{name: "f5", key: keyDown(vkF5, 0), want: "\x1b[15~"},
		{name: "f6", key: keyDown(vkF6, 0), want: "\x1b[17~"},
		{name: "f7", key: keyDown(vkF7, 0), want: "\x1b[18~"},
		{name: "f8", key: keyDown(vkF8, 0), want: "\x1b[19~"},
		{name: "f9", key: keyDown(vkF9, 0), want: "\x1b[20~"},
		{name: "f10", key: keyDown(vkF10, 0), want: "\x1b[21~"},
		{name: "f11", key: keyDown(vkF11, 0), want: "\x1b[23~"},
		{name: "f12", key: keyDown(vkF12, 0), want: "\x1b[24~"},
		{name: "shift f1", key: keyState(vkF1, 0, keyShiftPressed), want: "\x1b[1;2P"},
		{name: "alt f2", key: keyState(vkF2, 0, keyLeftAltPressed), want: "\x1b[1;3Q"},
		{name: "ctrl f3", key: keyState(vkF3, 0, keyLeftCtrlPressed), want: "\x1b[1;5R"},
		{name: "ctrl alt f4", key: keyState(vkF4, 0, keyLeftCtrlPressed|keyLeftAltPressed), want: "\x1b[1;7S"},
		{name: "shift f5", key: keyState(vkF5, 0, keyShiftPressed), want: "\x1b[15;2~"},
		{name: "alt f11", key: keyState(vkF11, 0, keyLeftAltPressed), want: "\x1b[23;3~"},
		{name: "ctrl f12", key: keyState(vkF12, 0, keyLeftCtrlPressed), want: "\x1b[24;5~"},
		{name: "repeat f1", key: keyRepeat(vkF1, 0, 2), want: "\x1bOP\x1bOP"},
		{name: "app cursor f1 unchanged", key: keyDown(vkF1, 0), modes: keyModes{ApplicationCursorKeys: true}, want: "\x1bOP"},
		{name: "f13 unhandled", key: keyDown(0x7C, 0), want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateKeys(t, []keyInput{tc.key}, tc.modes); got != tc.want {
				t.Fatalf("translated = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeyTranslatorKeypad(t *testing.T) {
	app := keyModes{ApplicationKeypad: true}
	keypadDigits := []struct {
		vk   uint16
		char uint16
		want string
	}{
		{vkNumPad0 + 0, '0', "\x1bOp"},
		{vkNumPad0 + 1, '1', "\x1bOq"},
		{vkNumPad0 + 2, '2', "\x1bOr"},
		{vkNumPad0 + 3, '3', "\x1bOs"},
		{vkNumPad0 + 4, '4', "\x1bOt"},
		{vkNumPad0 + 5, '5', "\x1bOu"},
		{vkNumPad0 + 6, '6', "\x1bOv"},
		{vkNumPad0 + 7, '7', "\x1bOw"},
		{vkNumPad0 + 8, '8', "\x1bOx"},
		{vkNumPad0 + 9, '9', "\x1bOy"},
	}
	for _, tc := range keypadDigits {
		wantChar := string(rune(tc.char))
		if got := translateKeys(t, []keyInput{keyDown(tc.vk, tc.char)}, app); got != tc.want {
			t.Errorf("application keypad %q = %q, want %q", wantChar, got, tc.want)
		}
		if got := translateKeys(t, []keyInput{keyDown(tc.vk, tc.char)}, keyModes{}); got != wantChar {
			t.Errorf("normal keypad %q = %q, want %q", wantChar, got, wantChar)
		}
	}

	operators := []struct {
		name string
		vk   uint16
		char uint16
		want string
	}{
		{name: "multiply", vk: vkMultiply, char: '*', want: "\x1bOj"},
		{name: "add", vk: vkAdd, char: '+', want: "\x1bOk"},
		{name: "separator", vk: vkSeparator, char: ',', want: "\x1bOl"},
		{name: "subtract", vk: vkSubtract, char: '-', want: "\x1bOm"},
		{name: "decimal", vk: vkDecimal, char: '.', want: "\x1bOn"},
		{name: "divide", vk: vkDivide, char: '/', want: "\x1bOo"},
	}
	for _, tc := range operators {
		wantChar := string(rune(tc.char))
		if got := translateKeys(t, []keyInput{keyDown(tc.vk, tc.char)}, app); got != tc.want {
			t.Errorf("application keypad %s = %q, want %q", tc.name, got, tc.want)
		}
		if got := translateKeys(t, []keyInput{keyDown(tc.vk, tc.char)}, keyModes{}); got != wantChar {
			t.Errorf("normal keypad %s = %q, want %q", tc.name, got, wantChar)
		}
	}

	more := []struct {
		name  string
		key   keyInput
		modes keyModes
		want  string
	}{
		{name: "repeat keypad five", key: keyRepeat(vkNumPad0+5, '5', 2), modes: app, want: "\x1bOu\x1bOu"},
		{name: "modified keypad is not ss3", key: keyState(vkNumPad0+5, '5', keyShiftPressed), modes: app, want: "5"},
		{name: "alt keypad is meta", key: keyState(vkNumPad0+5, '5', keyLeftAltPressed), modes: app, want: "\x1b5"},
		{name: "numpad enter application", key: keyState(vkReturn, '\r', keyEnhancedKey), modes: app, want: "\x1bOM"},
		{name: "numpad enter normal", key: keyState(vkReturn, '\r', keyEnhancedKey), modes: keyModes{}, want: "\r"},
		{name: "main enter in application keypad", key: keyDown(vkReturn, '\r'), modes: app, want: "\r"},
		{name: "app keypad with app cursor", key: keyDown(vkNumPad0+5, '5'), modes: keyModes{ApplicationKeypad: true, ApplicationCursorKeys: true}, want: "\x1bOu"},
	}
	for _, tc := range more {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateKeys(t, []keyInput{tc.key}, tc.modes); got != tc.want {
				t.Fatalf("translated = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeyTranslatorAlt(t *testing.T) {
	tests := []struct {
		name string
		key  keyInput
		want string
	}{
		{
			name: "alt letter is meta",
			key:  keyState('X', 'x', keyLeftAltPressed),
			want: "\x1bx",
		},
		{
			name: "alt repeat prefixes each character",
			key:  keyInput{KeyDown: true, RepeatCount: 2, VirtualKeyCode: 'X', UnicodeChar: 'x', ControlKeyState: keyRightAltPressed},
			want: "\x1bx\x1bx",
		},
		{
			name: "altgr is not meta",
			key:  keyState('Q', 'q', keyRightAltPressed|keyLeftCtrlPressed),
			want: "q",
		},
		{
			name: "alt enter",
			key:  keyState(vkReturn, '\r', keyLeftAltPressed),
			want: "\x1b\r",
		},
		{
			name: "alt backspace",
			key:  keyState(vkBack, 0x08, keyLeftAltPressed),
			want: "\x1b\x7f",
		},
		{
			name: "alt unicode",
			key:  keyState(0, '中', keyLeftAltPressed),
			want: "\x1b中",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateKeys(t, []keyInput{tc.key}, keyModes{}); got != tc.want {
				t.Fatalf("translated = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSplitAtExitByte(t *testing.T) {
	tests := []struct {
		name     string
		data     string
		exitByte byte
		prefix   string
		exit     bool
	}{
		{name: "no exit", data: "abc", exitByte: 0x1d, prefix: "abc"},
		{name: "exit in middle", data: "abc\x1ddef", exitByte: 0x1d, prefix: "abc", exit: true},
		{name: "exit only", data: "\x1d", exitByte: 0x1d, prefix: "", exit: true},
		{name: "prefix then exit", data: "\x1b\x1d", exitByte: 0x1d, prefix: "\x1b", exit: true},
		{name: "empty", data: "", exitByte: 0x1d, prefix: ""},
		{name: "first byte exits", data: "abc", exitByte: 'a', prefix: "", exit: true},
		{name: "nul exit byte", data: "a\x00b", exitByte: 0, prefix: "a", exit: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prefix, exit := splitAtExitByte([]byte(tc.data), tc.exitByte)
			if string(prefix) != tc.prefix || exit != tc.exit {
				t.Fatalf("splitAtExitByte(%q, %#x) = %q, %v; want %q, %v",
					tc.data, tc.exitByte, prefix, exit, tc.prefix, tc.exit)
			}
		})
	}
}

func TestExitByteAppliesToTranslatedKeys(t *testing.T) {
	translateExit := func(key keyInput, modes keyModes, exitByte byte) (string, bool) {
		var tr keyTranslator
		data := tr.appendKey(nil, key, modes)
		prefix, exit := splitAtExitByte(data, exitByte)
		return string(prefix), exit
	}
	ctrlClose := keyState(']', 0x1d, keyLeftCtrlPressed)
	up := keyDown(vkUp, 0)
	app := keyModes{ApplicationCursorKeys: true}
	tests := []struct {
		name     string
		key      keyInput
		modes    keyModes
		exitByte byte
		prefix   string
		exit     bool
	}{
		{name: "default ctrl close", key: ctrlClose, exitByte: DefaultExitByte, prefix: "", exit: true},
		{name: "default ctrl close in app mode", key: ctrlClose, modes: app, exitByte: DefaultExitByte, prefix: "", exit: true},
		{name: "ctrl c not exit", key: keyState('C', 0x03, keyLeftCtrlPressed), exitByte: DefaultExitByte, prefix: "\x03"},
		{name: "alt close contains exit byte in translated bytes", key: keyState(']', 0x1d, keyLeftAltPressed), exitByte: DefaultExitByte, prefix: "\x1b", exit: true},
		{name: "custom backspace exit", key: keyDown(vkBack, 0x08), exitByte: 0x7f, prefix: "", exit: true},
		{name: "custom enter exit", key: keyDown(vkReturn, '\r'), exitByte: '\r', prefix: "", exit: true},
		{name: "custom escape exit", key: keyDown(vkEscape, 0x1b), exitByte: 0x1b, prefix: "", exit: true},
		{name: "custom exit in arrow csi", key: up, exitByte: 0x1b, prefix: "", exit: true},
		{name: "custom exit after csi prefix", key: up, exitByte: 'A', prefix: "\x1b[", exit: true},
		{name: "custom exit in app arrow", key: up, modes: app, exitByte: 'A', prefix: "\x1bO", exit: true},
		{name: "custom exit in f1", key: keyDown(vkF1, 0), exitByte: 'P', prefix: "\x1bO", exit: true},
		{name: "custom exit in delete", key: keyDown(vkDelete, 0), exitByte: '~', prefix: "\x1b[3", exit: true},
		{name: "custom exit with alt letter", key: keyState('Q', 'q', keyLeftAltPressed), exitByte: 'q', prefix: "\x1b", exit: true},
		{name: "custom exit with alt meta prefix", key: keyState('Q', 'q', keyLeftAltPressed), exitByte: 0x1b, prefix: "", exit: true},
		{name: "custom exit not present", key: keyDown('Q', 'q'), exitByte: 0x1d, prefix: "q"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prefix, exit := translateExit(tc.key, tc.modes, tc.exitByte)
			if prefix != tc.prefix || exit != tc.exit {
				t.Fatalf("exit scan = %q, %v; want %q, %v", prefix, exit, tc.prefix, tc.exit)
			}
		})
	}
}

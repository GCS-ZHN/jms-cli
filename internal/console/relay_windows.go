//go:build windows

package console

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// maxConsoleInputRecords bounds one ReadConsoleInputW batch.
	maxConsoleInputRecords = 64
)

// ReadConsoleInputW is not wrapped by x/sys/windows, so the relay resolves it
// from kernel32 directly. The DLL is loaded through the system-DLL loader to
// avoid DLL preloading attacks.
var procReadConsoleInputW = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

// keyEventRecord mirrors KEY_EVENT_RECORD from wincon.h. The Win32 event union
// of INPUT_RECORD is 16 bytes; KEY_EVENT_RECORD is also 16 bytes, so this
// field represents the whole union.
type keyEventRecord struct {
	KeyDown         int32
	RepeatCount     uint16
	VirtualKeyCode  uint16
	VirtualScanCode uint16
	UnicodeChar     uint16
	ControlKeyState uint32
}

// consoleInputRecord mirrors INPUT_RECORD: a 16-bit event type, two bytes of
// padding, and the 16-byte event union. Only KEY_EVENT and
// WINDOW_BUFFER_SIZE_EVENT are consumed; focus, menu and mouse events are
// ignored.
type consoleInputRecord struct {
	EventType uint16
	_         uint16
	KeyEvent  keyEventRecord
}

// readConsoleInput reads up to len(records) already-available console input
// events. It does not wait for more events once the buffer has returned at
// least one, so it is only called when the input handle is signaled.
func readConsoleInput(handle windows.Handle, records []consoleInputRecord) (int, error) {
	if len(records) == 0 {
		return 0, nil
	}
	var read uint32
	ok, _, callErr := procReadConsoleInputW.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&records[0])),
		uintptr(len(records)),
		uintptr(unsafe.Pointer(&read)),
	)
	// LazyProc.Call takes uintptr arguments and is implemented in Go, so
	// KeepAlive pins the record buffer until the kernel call has returned.
	runtime.KeepAlive(records)
	if ok == 0 {
		if callErr == nil {
			callErr = errors.New("unknown error")
		}
		return 0, fmt.Errorf("ReadConsoleInputW: %w", callErr)
	}
	return int(read), nil
}

// consoleState is the console configuration saved before Relay changes it.
type consoleState struct {
	inHandle  windows.Handle
	outHandle windows.Handle
	inMode    uint32
	outMode   uint32
}

// saveConsoleState reads the console input and output modes without changing
// them. A console error here means the handles are not usable consoles, so
// there is nothing to restore.
func saveConsoleState(in, out windows.Handle) (consoleState, error) {
	state := consoleState{inHandle: in, outHandle: out}
	if err := windows.GetConsoleMode(in, &state.inMode); err != nil {
		return consoleState{}, fmt.Errorf("get console input mode: %w", err)
	}
	if err := windows.GetConsoleMode(out, &state.outMode); err != nil {
		return consoleState{}, fmt.Errorf("get console output mode: %w", err)
	}
	return state, nil
}

// apply switches the console to the relay's configuration:
//
//   - input: window events plus raw key events, with no line input, echo,
//     mouse input or ENABLE_PROCESSED_INPUT. Disabling processed input makes
//     Ctrl+C an ordinary key event that is forwarded as byte 0x03 instead of
//     terminating jms; disabling quick-edit prevents a text selection from
//     blocking console output.
//   - output: keep the existing bits and enable processed output and virtual
//     terminal processing so remote ANSI escape sequences are interpreted by
//     the console host. Go's os.File console write path converts the remote
//     UTF-8 stream to UTF-16 and supplies Unicode through WriteConsoleW, so no
//     output code page change is needed or made.
//
// Ctrl+Break is always a console control event rather than key input on
// Windows. It cannot be forwarded to the remote shell; the CLI signal watcher
// treats it as local cancellation (documented in login --help).
func (s consoleState) apply() error {
	const inputMode uint32 = windows.ENABLE_WINDOW_INPUT | windows.ENABLE_EXTENDED_FLAGS
	if err := windows.SetConsoleMode(s.inHandle, inputMode); err != nil {
		return fmt.Errorf("set console input mode: %w", err)
	}
	outputMode := s.outMode | windows.ENABLE_PROCESSED_OUTPUT |
		windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if err := windows.SetConsoleMode(s.outHandle, outputMode); err != nil {
		return fmt.Errorf("enable console virtual terminal processing: %w", err)
	}
	return nil
}

// restore puts back the saved input and output modes. It tries every step
// even if an earlier one fails and returns all errors so the caller can log
// them.
func (s consoleState) restore() []error {
	var errs []error
	if err := windows.SetConsoleMode(s.inHandle, s.inMode); err != nil {
		errs = append(errs, fmt.Errorf("restore console input mode: %w", err))
	}
	if err := windows.SetConsoleMode(s.outHandle, s.outMode); err != nil {
		errs = append(errs, fmt.Errorf("restore console output mode: %w", err))
	}
	return errs
}

// isConsole reports whether file refers to a console handle. GetConsoleMode
// fails with ERROR_INVALID_HANDLE for redirected files, pipes and NUL, so it
// distinguishes a real console from any other character device.
func isConsole(file *os.File) bool {
	if file == nil {
		return false
	}
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(file.Fd()), &mode) == nil
}

// checkInteractive requires real consoles for both stdin and stdout on
// Windows. Redirected interactive sessions are rejected instead of silently
// writing ANSI bytes to a pipe or reading key events from a file.
func checkInteractive(in *os.File, out io.Writer) error {
	if !isConsole(in) {
		return fmt.Errorf("console: interactive mode on Windows requires a real console on stdin (redirected input is not supported): %w", ErrNotTerminal)
	}
	outFile, ok := out.(*os.File)
	if !ok || !isConsole(outFile) {
		return fmt.Errorf("console: interactive mode on Windows requires a real console on stdout (redirected output is not supported): %w", ErrNotTerminal)
	}
	return nil
}

// consoleSize returns the visible console window size in character cells for
// an output console handle. The screen buffer may be taller than the visible
// window because of scrollback, so the window rectangle is used instead of
// the buffer size.
func consoleSize(handle windows.Handle) (cols, rows int, ok bool) {
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(handle, &info); err != nil {
		return 0, 0, false
	}
	cols = int(info.Window.Right) - int(info.Window.Left) + 1
	rows = int(info.Window.Bottom) - int(info.Window.Top) + 1
	if cols <= 0 || rows <= 0 {
		return 0, 0, false
	}
	return cols, rows, true
}

// LocalSize returns the dimensions of the visible console window, falling
// back to 80x24. Backends pass os.Stdin, which is a console input handle and
// cannot report the screen buffer size, so this tries file, then os.Stdout,
// then the process standard output handle.
func LocalSize(file *os.File) (cols, rows int) {
	if file != nil {
		if cols, rows, ok := consoleSize(windows.Handle(file.Fd())); ok {
			return cols, rows
		}
	}
	if os.Stdout != nil {
		if cols, rows, ok := consoleSize(windows.Handle(os.Stdout.Fd())); ok {
			return cols, rows
		}
	}
	if handle, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE); err == nil {
		if cols, rows, ok := consoleSize(handle); ok {
			return cols, rows
		}
	}
	return 80, 24
}

// Relay enters raw console event mode on the local Windows console and relays
// between it and remote. It returns nil when translated input contains
// ExitByte (default Ctrl+]), when the remote closes normally, or when its
// output reaches EOF. Context cancellation, console setup failures, console
// input failures and local/remote I/O failures return an error. The saved
// input and output modes are restored before Relay returns on every path after
// they were read, including errors, Ctrl+], cancellation and remote EOF.
//
// A real console is required on both stdin and stdout. When either is
// redirected, remote is closed and ErrNotTerminal (wrapped with Windows
// detail) is returned before any console state is changed.
//
// Remote output is copied with io.Copy to opts.Out, which must be an *os.File
// for a real console. Go's os.File console write path converts the remote
// UTF-8 stream to UTF-16 and writes it with WriteConsoleW; with
// ENABLE_PROCESSED_OUTPUT and ENABLE_VIRTUAL_TERMINAL_PROCESSING set, the
// console host interprets the ANSI/VT escape sequences in that stream. The
// relay does not change the console output code page.
//
// The output copy also feeds a terminalModeTracker so DECCKM (application
// cursor keys) and DECKPAM/DECKPNM (application keypad) requests from the
// remote application control how unmodified local keys are encoded. Ctrl+Break
// is always a console control event on Windows rather than key input; it
// requests local cancellation through the CLI signal watcher and is not
// forwarded to the remote shell.
func Relay(ctx context.Context, remote Remote, opts Options) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if remote == nil {
		return errors.New("console: nil remote")
	}
	if opts.In == nil {
		opts.In = os.Stdin
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.ExitByte == 0 {
		opts.ExitByte = DefaultExitByte
	}
	if err := checkInteractive(opts.In, opts.Out); err != nil {
		_ = remote.Close()
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = remote.Close()
		return err
	}

	inHandle := windows.Handle(opts.In.Fd())
	outFile := opts.Out.(*os.File) // checkInteractive verified the concrete type
	outHandle := windows.Handle(outFile.Fd())

	state, err := saveConsoleState(inHandle, outHandle)
	if err != nil {
		_ = remote.Close()
		return fmt.Errorf("console: %w", err)
	}
	// Registered before the remote shutdown defer so restoration runs last:
	// the output copier must stop before the console modes are put back.
	defer func() {
		for _, restoreErr := range state.restore() {
			slog.Debug("console: restore console state failed", "error", restoreErr)
		}
	}()
	if err := state.apply(); err != nil {
		_ = remote.Close()
		return fmt.Errorf("console: %w", err)
	}

	modeTracker := &terminalModeTracker{}
	copyDone := make(chan error, 1)
	copyExited := make(chan struct{})
	go func() {
		defer close(copyExited)
		// Feed the mode tracker with every remote output chunk before it
		// reaches the console; the tracker handles sequences split across
		// reads.
		out := modeTrackingWriter{tracker: modeTracker, w: opts.Out}
		_, copyErr := io.Copy(out, remote)
		copyDone <- copyErr
	}()
	// Runs before console state is restored. Closing the remote stream
	// unblocks the copier, and the bounded wait avoids hanging on a broken
	// backend.
	defer func() {
		_ = remote.Close()
		select {
		case <-copyExited:
		case <-time.After(closeWait):
			slog.Debug("console: remote output did not stop after close")
		}
	}()

	resize := func() {
		cols, rows, ok := consoleSize(outHandle)
		if !ok {
			cols, rows = 80, 24
		}
		if err := remote.Resize(cols, rows); err != nil {
			slog.Debug("console: resize failed", "error", err)
		}
	}
	resize()

	translator := keyTranslator{}
	records := make([]consoleInputRecord, maxConsoleInputRecords)
	pending := make([]byte, 0, 256)
	for {
		select {
		case copyErr := <-copyDone:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if copyErr == nil || errors.Is(copyErr, io.EOF) {
				return nil
			}
			return fmt.Errorf("console: read remote: %w", copyErr)
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Waiting on the console input handle with the same bounded interval as
		// the Unix poll lets the loop notice remote EOF and context
		// cancellation even while the user is not pressing keys.
		waitEvent, waitErr := windows.WaitForSingleObject(inHandle, uint32(pollInterval/time.Millisecond))
		if waitErr != nil {
			return fmt.Errorf("console: wait for console input: %w", waitErr)
		}
		switch waitEvent {
		case windows.WAIT_OBJECT_0:
		case uint32(windows.WAIT_TIMEOUT):
			continue
		default:
			return fmt.Errorf("console: wait for console input: unexpected result %#x", waitEvent)
		}

		count, readErr := readConsoleInput(inHandle, records)
		if readErr != nil {
			return fmt.Errorf("console: read console input: %w", readErr)
		}
		pending = pending[:0]
		exited := false
		for i := 0; i < count; i++ {
			record := &records[i]
			switch record.EventType {
			case windows.KEY_EVENT:
				key := keyInput{
					KeyDown:         record.KeyEvent.KeyDown != 0,
					RepeatCount:     record.KeyEvent.RepeatCount,
					VirtualKeyCode:  record.KeyEvent.VirtualKeyCode,
					UnicodeChar:     record.KeyEvent.UnicodeChar,
					ControlKeyState: record.KeyEvent.ControlKeyState,
				}
				pending = translator.appendKey(pending, key, modeTracker.current())
				// A terminal file-transfer Remote can carry arbitrary bytes.
				// While its filter reports an active transfer, the exit byte is
				// protocol data, not a local disconnect request.
				if !suppressExitByte(remote) {
					if prefix, exit := splitAtExitByte(pending, opts.ExitByte); exit {
						pending = prefix
						exited = true
					}
				}
			case windows.WINDOW_BUFFER_SIZE_EVENT:
				// The event only signals that the window changed; the visible
				// size is read from the screen buffer because the event's
				// COORD is the buffer size, not necessarily the visible window.
				resize()
			}
			if exited {
				break
			}
		}
		if len(pending) > 0 {
			if _, err := remote.Write(pending); err != nil {
				return fmt.Errorf("console: send input: %w", err)
			}
		}
		if exited {
			return nil
		}
	}
}

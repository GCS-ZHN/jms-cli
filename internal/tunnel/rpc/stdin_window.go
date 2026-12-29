package rpc

import (
	"fmt"
	"strconv"
	"strings"
)

// Stdin flow-control window bounds. The default matches the historical
// helper queue budget for 32 KiB chunks. The maximum is a hard protocol bound
// so a malformed or malicious helper cannot make a client accumulate
// unbounded credit; tunable helpers may advertise any validated size up to it.
const (
	// DefaultStdinWindow is the default helper stdin byte-credit window (1 MiB).
	DefaultStdinWindow = 1 << 20
	// MinStdinWindow is the smallest configurable helper stdin window (32 KiB).
	MinStdinWindow = ChunkSize
	// MaxStdinWindow is the largest helper stdin window accepted by clients and
	// by --stdin-window validation (64 MiB).
	MaxStdinWindow = 64 << 20
)

// ParseByteSize parses a positive byte size with an optional binary suffix.
// Plain digits are bytes; K/KB/KiB, M/MB/MiB and G/GB/GiB multiply by
// 1024/1024^2/1024^3 (case-insensitive). Signs, fractions and overflow are
// rejected.
func ParseByteSize(value string) (int, error) {
	s := strings.TrimSpace(value)
	if s == "" {
		return 0, fmt.Errorf("size is empty")
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("size %q must start with digits", value)
	}
	num, err := strconv.ParseUint(s[:i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", value)
	}
	suffix := strings.ToLower(strings.TrimSpace(s[i:]))
	var mult uint64 = 1
	switch suffix {
	case "", "b":
	case "k", "kb", "kib":
		mult = 1 << 10
	case "m", "mb", "mib":
		mult = 1 << 20
	case "g", "gb", "gib":
		mult = 1 << 30
	default:
		return 0, fmt.Errorf("unknown size suffix %q", s[i:])
	}
	maxInt := uint64(^uint(0) >> 1)
	if num > maxInt/mult {
		return 0, fmt.Errorf("size %q is too large", value)
	}
	return int(num * mult), nil
}

// ParseStdinWindow parses and validates a --stdin-window value. Zero is not a
// valid explicit value; the flag default is 1MiB.
func ParseStdinWindow(value string) (int, error) {
	n, err := ParseByteSize(value)
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, fmt.Errorf("size must be at least %d bytes", MinStdinWindow)
	}
	if err := ValidateStdinWindow(n); err != nil {
		return 0, err
	}
	return n, nil
}

// ValidateStdinWindow checks an explicit stdin window. Zero selects the
// default and is accepted for programmatic configuration.
func ValidateStdinWindow(n int) error {
	if n == 0 {
		return nil
	}
	if n < MinStdinWindow || n > MaxStdinWindow {
		return fmt.Errorf("stdin window must be between %d and %d bytes", MinStdinWindow, MaxStdinWindow)
	}
	return nil
}

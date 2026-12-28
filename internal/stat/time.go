package stat

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

// defaultLocation returns the default snapshot timezone. time/tzdata is
// embedded in this package so static binaries can resolve Asia/Shanghai even
// on systems without zoneinfo files.
func defaultLocation() *time.Location {
	loc, err := time.LoadLocation(DefaultTimezone)
	if err != nil {
		// Unreachable with embedded tzdata; keep a fixed-offset fallback
		// instead of failing snapshot collection.
		return time.FixedZone(DefaultTimezone, 8*60*60)
	}
	return loc
}

// invalidTimestamp returns the user-facing parse failure for timestamps.
func invalidTimestamp() error {
	return &Error{Message: "Invalid timestamp; use an ISO date or datetime."}
}

// ParseTimestamp parses an ISO date/datetime or JumpServer display timestamp.
//
// Accepted forms include:
//   - JumpServer display form: "2026/12/27 10:00:00 +0800" (also with
//     "+08:00", "Z", "+080000" or "+08" offsets).
//   - Extended and basic ISO dates: "2026-12-27", "20261227", ISO week dates
//     such as "2026-W52-7" or "2026W527".
//   - Date-times separated by "T", "t", a space or any other single
//     non-digit character, with optional seconds and fractional seconds:
//     "2026-12-27T10:00", "2026-12-27 10:00:00.5", "20261227T100001".
//   - Explicit offsets "Z", "+08", "+0800", "+08:00", "+08:00:30".
//
// Offset-free values are interpreted in loc (nil selects Asia/Shanghai), and
// the returned time is always converted to loc. Fractions are truncated to
// microseconds, matching Python's datetime precision; a fraction after any
// time component is treated as fractional seconds as Python's
// datetime.fromisoformat does.
//
// Invalid or blank input returns an *Error matching ErrSnapshot.
func ParseTimestamp(value string, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = defaultLocation()
	}
	if strings.TrimSpace(value) == "" {
		return time.Time{}, invalidTimestamp()
	}
	if parsed, ok := parseDisplayTimestamp(value); ok {
		return parsed.In(loc), nil
	}
	if parsed, ok := parseISOTimestamp(value, loc); ok {
		return parsed.In(loc), nil
	}
	return time.Time{}, invalidTimestamp()
}

// Midnight returns midnight at the start of day's calendar date in loc. A nil
// loc selects Asia/Shanghai. day is first converted to loc, so a UTC instant
// near midnight yields the local calendar date.
func Midnight(day time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = defaultLocation()
	}
	year, month, date := day.In(loc).Date()
	return time.Date(year, month, date, 0, 0, 0, 0, loc)
}

// FormatTimestamp renders t in its own location in ISO 8601 form with an
// explicit numeric offset, matching Python's datetime.isoformat(): six
// fractional digits are included only when the fractional part is nonzero,
// and offset seconds are included only when nonzero (for example historical
// local-mean-time offsets).
func FormatTimestamp(t time.Time) string {
	text := t.Format("2006-01-02T15:04:05")
	if micro := t.Nanosecond() / 1000; micro != 0 {
		text += fmt.Sprintf(".%06d", micro)
	}
	_, offset := t.Zone()
	sign := '+'
	if offset < 0 {
		sign = '-'
		offset = -offset
	}
	hours := offset / 3600
	minutes := (offset % 3600) / 60
	seconds := offset % 60
	if seconds != 0 {
		return fmt.Sprintf("%s%c%02d:%02d:%02d", text, sign, hours, minutes, seconds)
	}
	return fmt.Sprintf("%s%c%02d:%02d", text, sign, hours, minutes)
}

// displayPattern matches Python's strptime("%Y/%m/%d %H:%M:%S %z") display
// timestamp: single-digit month/day/hour fields are accepted, and the offset
// is an explicit numeric offset or Z.
var displayPattern = regexp.MustCompile(
	`^(\d{4})/(\d{1,2})/(\d{1,2}) (\d{1,2}):(\d{1,2}):(\d{1,2})(?:[.,](\d+))? ([+-]\d{2}:?\d{2}(?::?\d{2}(?:[.,]\d+)?)?|Z)$`)

// parseDisplayTimestamp parses JumpServer's display timestamp format.
func parseDisplayTimestamp(value string) (time.Time, bool) {
	match := displayPattern.FindStringSubmatch(value)
	if match == nil {
		return time.Time{}, false
	}
	year, okY := parseFixedInt(match[1])
	month, okM := parseFixedInt(match[2])
	day, okD := parseFixedInt(match[3])
	hour, okH := parseFixedInt(match[4])
	minute, okMin := parseFixedInt(match[5])
	second, okS := parseFixedInt(match[6])
	if !okY || !okM || !okD || !okH || !okMin || !okS {
		return time.Time{}, false
	}
	if !validCalendarDate(year, month, day) || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	offset, ok := parseISOOffset(match[8])
	if !ok {
		return time.Time{}, false
	}
	micro := 0
	if match[7] != "" {
		micro = parseFractionMicroseconds(match[7])
	}
	return time.Date(year, time.Month(month), day, hour, minute, second, micro*1000,
		time.FixedZone("", offset)), true
}

// parseISOTimestamp parses the ISO forms accepted by Python's
// datetime.fromisoformat and applies loc to offset-free values.
func parseISOTimestamp(value string, loc *time.Location) (time.Time, bool) {
	year, month, day, rest, ok := parseISODate(value)
	if !ok {
		return time.Time{}, false
	}
	if rest == "" {
		return time.Date(year, time.Month(month), day, 0, 0, 0, 0, loc), true
	}
	// Any single non-digit character may separate date and time, matching
	// fromisoformat (T, t, space, ...).
	if isASCIIDigit(rest[0]) {
		return time.Time{}, false
	}
	rest = rest[1:]
	if rest == "" {
		return time.Time{}, false
	}

	timeText := rest
	offsetText := ""
	switch {
	case strings.HasSuffix(rest, "Z"):
		timeText = rest[:len(rest)-1]
		offsetText = "Z"
	default:
		if idx := strings.IndexAny(rest, "+-"); idx >= 0 {
			timeText = rest[:idx]
			offsetText = rest[idx:]
		}
	}
	if offsetText != "" {
		// fromisoformat tolerates one space between the time and an offset.
		timeText = strings.TrimSuffix(timeText, " ")
	}
	hour, minute, second, micro, ok := parseISOTime(timeText)
	if !ok {
		return time.Time{}, false
	}
	zone := loc
	if offsetText != "" {
		offset, ok := parseISOOffset(offsetText)
		if !ok {
			return time.Time{}, false
		}
		zone = time.FixedZone("", offset)
	}
	return time.Date(year, time.Month(month), day, hour, minute, second, micro*1000, zone), true
}

// parseISODate parses a calendar date ("2026-12-27", "20261227") or ISO week
// date ("2026-W52-7", "2026W527") from the start of value. The remaining
// suffix is returned unmodified.
func parseISODate(value string) (year, month, day int, rest string, ok bool) {
	// Extended calendar date: YYYY-MM-DD.
	if len(value) >= 10 && isASCIIDigit(value[0]) && value[4] == '-' && value[7] == '-' {
		y, okY := parseFixedInt(value[0:4])
		m, okM := parseFixedInt(value[5:7])
		d, okD := parseFixedInt(value[8:10])
		if !okY || !okM || !okD || !validCalendarDate(y, m, d) {
			return 0, 0, 0, "", false
		}
		return y, m, d, value[10:], true
	}
	// Extended ISO week date: YYYY-Www[-D].
	if len(value) >= 8 && isASCIIDigit(value[0]) && value[4] == '-' && value[5] == 'W' {
		y, okY := parseFixedInt(value[0:4])
		w, okW := parseFixedInt(value[6:8])
		if !okY || !okW {
			return 0, 0, 0, "", false
		}
		weekday := 1
		suffix := value[8:]
		if len(suffix) >= 2 && suffix[0] == '-' && isASCIIDigit(suffix[1]) {
			weekday = int(suffix[1] - '0')
			suffix = suffix[2:]
		}
		y, m, d, ok := isoWeekDate(y, w, weekday)
		if !ok {
			return 0, 0, 0, "", false
		}
		return y, m, d, suffix, true
	}
	// Basic calendar date: YYYYMMDD.
	if len(value) >= 8 && allASCIIDigits(value[0:8]) {
		y, _ := parseFixedInt(value[0:4])
		m, _ := parseFixedInt(value[4:6])
		d, _ := parseFixedInt(value[6:8])
		if !validCalendarDate(y, m, d) {
			return 0, 0, 0, "", false
		}
		return y, m, d, value[8:], true
	}
	// Basic ISO week date: YYYYWww[D].
	if len(value) >= 7 && isASCIIDigit(value[0]) && value[4] == 'W' {
		y, okY := parseFixedInt(value[0:4])
		w, okW := parseFixedInt(value[5:7])
		if !okY || !okW {
			return 0, 0, 0, "", false
		}
		weekday := 1
		suffix := value[7:]
		if len(suffix) >= 1 && isASCIIDigit(suffix[0]) {
			weekday = int(suffix[0] - '0')
			suffix = suffix[1:]
		}
		y, m, d, ok := isoWeekDate(y, w, weekday)
		if !ok {
			return 0, 0, 0, "", false
		}
		return y, m, d, suffix, true
	}
	return 0, 0, 0, "", false
}

// parseISOTime parses an ISO time of the form HH, HH:MM, HH:MM:SS, HHMM or
// HHMMSS with an optional fractional part. A fraction is always interpreted
// as fractional seconds, matching Python's fromisoformat behavior for forms
// such as "10.5" and "10:30.5".
func parseISOTime(value string) (hour, minute, second, micro int, ok bool) {
	if value == "" {
		return 0, 0, 0, 0, false
	}
	text := value
	fraction := ""
	if idx := strings.IndexAny(text, ".,"); idx >= 0 {
		fraction = text[idx+1:]
		text = text[:idx]
		if fraction == "" || !allASCIIDigits(fraction) {
			return 0, 0, 0, 0, false
		}
	}
	var parts []string
	if strings.Contains(text, ":") {
		parts = strings.Split(text, ":")
		if len(parts) < 1 || len(parts) > 3 {
			return 0, 0, 0, 0, false
		}
		for _, part := range parts {
			if len(part) != 2 || !allASCIIDigits(part) {
				return 0, 0, 0, 0, false
			}
		}
	} else {
		if !allASCIIDigits(text) {
			return 0, 0, 0, 0, false
		}
		switch len(text) {
		case 2:
			parts = []string{text}
		case 4:
			parts = []string{text[:2], text[2:]}
		case 6:
			parts = []string{text[:2], text[2:4], text[4:]}
		default:
			return 0, 0, 0, 0, false
		}
	}
	hour, _ = strconv.Atoi(parts[0])
	if hour > 23 {
		return 0, 0, 0, 0, false
	}
	if len(parts) > 1 {
		minute, _ = strconv.Atoi(parts[1])
		if minute > 59 {
			return 0, 0, 0, 0, false
		}
	}
	if len(parts) > 2 {
		second, _ = strconv.Atoi(parts[2])
		if second > 59 {
			return 0, 0, 0, 0, false
		}
	}
	if fraction != "" {
		micro = parseFractionMicroseconds(fraction)
	}
	return hour, minute, second, micro, true
}

// parseISOOffset parses Z or a numeric UTC offset (+08, +0800, +08:00,
// +08:00:30, ...) into seconds east of UTC. Offsets must be strictly within
// ±24 hours, matching Python's datetime.timezone rules.
func parseISOOffset(value string) (int, bool) {
	if value == "Z" {
		return 0, true
	}
	if len(value) < 3 {
		return 0, false
	}
	sign := 1
	switch value[0] {
	case '+':
	case '-':
		sign = -1
	default:
		return 0, false
	}
	body := value[1:]
	// Offsets may carry fractional seconds; they do not affect the offset at
	// this precision but are still validated.
	if idx := strings.IndexAny(body, ".,"); idx >= 0 {
		fraction := body[idx+1:]
		if fraction == "" || !allASCIIDigits(fraction) {
			return 0, false
		}
		body = body[:idx]
	}
	var parts []string
	if strings.Contains(body, ":") {
		parts = strings.Split(body, ":")
		if len(parts) < 1 || len(parts) > 3 {
			return 0, false
		}
		for _, part := range parts {
			if len(part) != 2 || !allASCIIDigits(part) {
				return 0, false
			}
		}
	} else {
		if !allASCIIDigits(body) {
			return 0, false
		}
		switch len(body) {
		case 2:
			parts = []string{body}
		case 4:
			parts = []string{body[:2], body[2:]}
		case 6:
			parts = []string{body[:2], body[2:4], body[4:]}
		default:
			return 0, false
		}
	}
	hours, _ := strconv.Atoi(parts[0])
	minutes, seconds := 0, 0
	if len(parts) > 1 {
		minutes, _ = strconv.Atoi(parts[1])
	}
	if len(parts) > 2 {
		seconds, _ = strconv.Atoi(parts[2])
	}
	if hours > 23 || minutes > 59 || seconds > 59 {
		return 0, false
	}
	total := sign * (hours*3600 + minutes*60 + seconds)
	if total <= -24*3600 || total >= 24*3600 {
		return 0, false
	}
	return total, true
}

// parseFractionMicroseconds converts fractional-second digits to
// microseconds, truncating digits beyond microsecond precision.
func parseFractionMicroseconds(digits string) int {
	micro := 0
	for i := 0; i < 6; i++ {
		micro *= 10
		if i < len(digits) {
			micro += int(digits[i] - '0')
		}
	}
	return micro
}

// validCalendarDate reports whether year-month-day is a real Gregorian date.
func validCalendarDate(year, month, day int) bool {
	if year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 {
		return false
	}
	return day <= daysInMonth(year, month)
}

// daysInMonth returns the number of days in month of year.
func daysInMonth(year, month int) int {
	switch month {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	default:
		return 0
	}
}

// isoWeekDate converts an ISO week date (weekday 1=Monday..7=Sunday) to a
// calendar date, validating that the ISO year and week round-trip.
func isoWeekDate(year, week, weekday int) (int, int, int, bool) {
	if year < 1 || year > 9999 || week < 1 || week > 53 || weekday < 1 || weekday > 7 {
		return 0, 0, 0, false
	}
	jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
	mondayOffset := (int(jan4.Weekday()) + 6) % 7
	week1Monday := jan4.AddDate(0, 0, -mondayOffset)
	target := week1Monday.AddDate(0, 0, (week-1)*7+(weekday-1))
	isoYear, isoWeek := target.ISOWeek()
	if isoYear != year || isoWeek != week {
		return 0, 0, 0, false
	}
	y, m, d := target.Date()
	return y, int(m), d, true
}

// isASCIIDigit reports whether b is an ASCII decimal digit.
func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }

// allASCIIDigits reports whether s is non-empty and made only of ASCII
// decimal digits.
func allASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

// parseFixedInt parses an all-digit ASCII string into an int.
func parseFixedInt(s string) (int, bool) {
	if !allASCIIDigits(s) {
		return 0, false
	}
	value, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return value, true
}

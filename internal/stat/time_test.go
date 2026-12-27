package stat

import (
	"errors"
	"testing"
	"time"
)

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("LoadLocation(%q): %v", name, err)
	}
	return loc
}

// TestParseTimestampMatchesPythonOracle covers the ISO/display forms accepted
// by the installed Python jumpserver.stats.timestamp oracle, including offset
// conversion into the requested timezone and microsecond truncation.
func TestParseTimestampMatchesPythonOracle(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	cases := []struct {
		input string
		want  string
	}{
		{input: "2026-12-27", want: "2026-12-27T00:00:00+08:00"},
		{input: "2026-12-27 10:00", want: "2026-12-27T10:00:00+08:00"},
		{input: "2026-12-27T10:00", want: "2026-12-27T10:00:00+08:00"},
		{input: "2026-12-27 10:00:01", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-12-27T10:00:01", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-12-27T10:00:01Z", want: "2026-12-27T18:00:01+08:00"},
		{input: "2026-12-27T10:00:01+0800", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-12-27T10:00:01+08:00", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-12-27T10:00:01-05:30", want: "2026-12-27T23:30:01+08:00"},
		{input: "2026-12-27T10:00:01.5+08:00", want: "2026-12-27T10:00:01.500000+08:00"},
		{input: "2026-12-27T10:00:01.123456789+08:00", want: "2026-12-27T10:00:01.123456+08:00"},
		{input: "2026/12/27 10:00:01 +0800", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026/1/2 03:04:05 +0800", want: "2026-01-02T03:04:05+08:00"},
		{input: "2026/12/2 03:04:05 +0800", want: "2026-12-02T03:04:05+08:00"},
		{input: "2026/12/27 10:00:01 +08:00", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026/12/27 10:00:01 Z", want: "2026-12-27T18:00:01+08:00"},
		{input: "2026/12/27 10:00:01 +080000", want: "2026-12-27T10:00:01+08:00"},
		{input: "20261227", want: "2026-12-27T00:00:00+08:00"},
		{input: "20261227T100001", want: "2026-12-27T10:00:01+08:00"},
		{input: "20261227T100001+0800", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-12-27 10:00:01+08", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-12-27 10:00:01 +0800", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-W52-7", want: "2026-12-27T00:00:00+08:00"},
		{input: "2026-W52", want: "2026-12-21T00:00:00+08:00"},
		{input: "2026W527", want: "2026-12-27T00:00:00+08:00"},
		{input: "2026-W52-7T10:00", want: "2026-12-27T10:00:00+08:00"},
		{input: "2026-W53-1", want: "2026-12-28T00:00:00+08:00"},
		{input: "2020-W53-7", want: "2021-01-03T00:00:00+08:00"},
		{input: "2026-12-27T10:00:01,5+08:00", want: "2026-12-27T10:00:01.500000+08:00"},
		{input: "2026-12-27T10", want: "2026-12-27T10:00:00+08:00"},
		{input: "2026-12-27T1000", want: "2026-12-27T10:00:00+08:00"},
		{input: "2026-12-27t10:00", want: "2026-12-27T10:00:00+08:00"},
		{input: "2026-12-27x10:00", want: "2026-12-27T10:00:00+08:00"},
		{input: "2026-12-27T10:00:01+080000", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-12-27T10.5", want: "2026-12-27T10:00:00.500000+08:00"},
		{input: "2026-12-27T10:30.5", want: "2026-12-27T10:30:00.500000+08:00"},
		{input: "2026-12-27T10:30:15.1234567", want: "2026-12-27T10:30:15.123456+08:00"},
		{input: "2026-12-27T10:00:00 +08:00", want: "2026-12-27T10:00:00+08:00"},
		{input: "20261227 100001", want: "2026-12-27T10:00:01+08:00"},
		{input: "2026-12-27T10:00:00.5Z", want: "2026-12-27T18:00:00.500000+08:00"},
		{input: "0001-01-01", want: "0001-01-01T00:00:00+08:05:43"},
		{input: "9999-12-31T23:59:59+23:59", want: "9999-12-31T08:00:59+08:00"},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			parsed, err := ParseTimestamp(tc.input, loc)
			if err != nil {
				t.Fatalf("ParseTimestamp(%q): %v", tc.input, err)
			}
			if got := FormatTimestamp(parsed); got != tc.want {
				t.Errorf("ParseTimestamp(%q) = %s, want %s", tc.input, got, tc.want)
			}
		})
	}
}

func TestParseTimestampRejectsInvalidForms(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	invalid := []string{
		"",
		"   ",
		"bogus",
		" 2026-12-27",
		"2026-12-27 ",
		"2026-02-30",
		"2026-13-01",
		"2026-12-27T24:00:00",
		"2026-12-27T10:00:60",
		"2026-12-27T10:00:00+24:00",
		"2026-12-27T10:00:00+23:60",
		"2026-W52-8",
		"2026-W00-1",
		"2026-12-27T1:00",
		"2026-12-27T10:0",
		"2026-12-27T10:00:00+8",
		"2026-12-27T10:00:00z",
		"2026-12-27T",
		"2026-12-27Z",
		"2026/12/27 10:00:01",
		"2026-12-27 10:00:00  +0800",
		"2026-12-27T10:00:00.",
		"2026-12-27T10:00:00+",
		"2026-12-27T10000",
		"2026-12-2710:00",
	}
	for _, input := range invalid {
		t.Run(input, func(t *testing.T) {
			_, err := ParseTimestamp(input, loc)
			if err == nil {
				t.Fatalf("ParseTimestamp(%q) succeeded, want error", input)
			}
			var statErr *Error
			if !errors.As(err, &statErr) {
				t.Fatalf("error type = %T, want *Error", err)
			}
			if !errors.Is(err, ErrSnapshot) {
				t.Errorf("errors.Is(err, ErrSnapshot) = false")
			}
			want := "Invalid timestamp; use an ISO date or datetime."
			if err.Error() != want {
				t.Errorf("error = %q, want %q", err.Error(), want)
			}
		})
	}
}

func TestParseTimestampTimezoneInterpretation(t *testing.T) {
	utc := mustLocation(t, "UTC")
	shanghai := mustLocation(t, DefaultTimezone)
	newYork := mustLocation(t, "America/New_York")

	cases := []struct {
		name  string
		input string
		loc   *time.Location
		want  string
	}{
		{name: "naive_uses_utc", input: "2026-12-27 10:00:00", loc: utc, want: "2026-12-27T10:00:00+00:00"},
		{name: "naive_uses_new_york_winter", input: "2026-12-27 10:00:00", loc: newYork, want: "2026-12-27T10:00:00-05:00"},
		{name: "naive_uses_new_york_summer", input: "2026-07-01 10:00:00", loc: newYork, want: "2026-07-01T10:00:00-04:00"},
		{name: "utc_converted_to_new_york", input: "2026-12-27T10:00:00Z", loc: newYork, want: "2026-12-27T05:00:00-05:00"},
		{name: "shanghai_converted_to_utc", input: "2026-12-27 10:00:00 +0800", loc: utc, want: "2026-12-27T02:00:00+00:00"},
		{name: "nil_loc_defaults_to_shanghai", input: "2026-12-27 10:00:00", loc: nil, want: "2026-12-27T10:00:00+08:00"},
		{name: "display_offset_converted", input: "2026/12/27 10:00:00 +0800", loc: shanghai, want: "2026-12-27T10:00:00+08:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := ParseTimestamp(tc.input, tc.loc)
			if err != nil {
				t.Fatalf("ParseTimestamp: %v", err)
			}
			if got := FormatTimestamp(parsed); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestMidnight(t *testing.T) {
	shanghai := mustLocation(t, DefaultTimezone)
	newYork := mustLocation(t, "America/New_York")
	cases := []struct {
		name string
		day  time.Time
		loc  *time.Location
		want string
	}{
		{
			name: "same_day_shanghai",
			day:  time.Date(2026, 12, 27, 12, 0, 0, 0, shanghai),
			loc:  shanghai,
			want: "2026-12-27T00:00:00+08:00",
		},
		{
			name: "utc_instant_crosses_shanghai_midnight",
			day:  time.Date(2026, 12, 27, 16, 30, 0, 0, time.UTC),
			loc:  shanghai,
			want: "2026-12-28T00:00:00+08:00",
		},
		{
			name: "dst_aware_new_york",
			day:  time.Date(2026, 7, 1, 2, 0, 0, 0, time.UTC),
			loc:  newYork,
			want: "2026-06-30T00:00:00-04:00",
		},
		{
			name: "nil_loc_defaults_to_shanghai",
			day:  time.Date(2026, 12, 27, 16, 30, 0, 0, time.UTC),
			loc:  nil,
			want: "2026-12-28T00:00:00+08:00",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Midnight(tc.day, tc.loc)
			if formatted := FormatTimestamp(got); formatted != tc.want {
				t.Errorf("Midnight = %s, want %s", formatted, tc.want)
			}
		})
	}
}

func TestFormatTimestamp(t *testing.T) {
	loc := mustLocation(t, DefaultTimezone)
	cases := []struct {
		name string
		at   time.Time
		want string
	}{
		{
			name: "no_fraction",
			at:   time.Date(2026, 12, 27, 10, 0, 1, 0, loc),
			want: "2026-12-27T10:00:01+08:00",
		},
		{
			name: "microseconds",
			at:   time.Date(2026, 12, 27, 10, 0, 1, 500000000, loc),
			want: "2026-12-27T10:00:01.500000+08:00",
		},
		{
			name: "nanoseconds_truncate_to_microseconds",
			at:   time.Date(2026, 12, 27, 10, 0, 1, 123456789, loc),
			want: "2026-12-27T10:00:01.123456+08:00",
		},
		{
			name: "sub_microsecond_is_omitted",
			at:   time.Date(2026, 12, 27, 10, 0, 1, 999, loc),
			want: "2026-12-27T10:00:01+08:00",
		},
		{
			name: "utc_offset",
			at:   time.Date(2026, 12, 27, 10, 0, 1, 0, time.UTC),
			want: "2026-12-27T10:00:01+00:00",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FormatTimestamp(tc.at); got != tc.want {
				t.Errorf("FormatTimestamp = %s, want %s", got, tc.want)
			}
		})
	}
}

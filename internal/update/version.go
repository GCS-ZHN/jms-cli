package update

import (
	"fmt"
	"strconv"
	"strings"
)

type semver struct {
	parts [3]uint64
	pre   []string
}

func parseStableVersion(s string) (semver, error) {
	var v semver
	if s == "" || strings.ContainsAny(s, "-+ \t\r\n") {
		return v, fmt.Errorf("not a stable release version")
	}
	fields := strings.Split(s, ".")
	if len(fields) != 3 {
		return v, fmt.Errorf("not a stable release version")
	}
	for i, f := range fields {
		if f == "" || (len(f) > 1 && f[0] == '0') {
			return v, fmt.Errorf("not a stable release version")
		}
		n, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return v, fmt.Errorf("not a stable release version")
		}
		v.parts[i] = n
	}
	return v, nil
}

func compareSemver(a, b semver) int {
	for i := range a.parts {
		if a.parts[i] < b.parts[i] {
			return -1
		}
		if a.parts[i] > b.parts[i] {
			return 1
		}
	}
	return comparePrerelease(a.pre, b.pre)
}

// comparePrerelease implements SemVer 2.0 precedence. An empty prerelease is
// newer than any non-empty one.
func comparePrerelease(a, b []string) int {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	if len(a) == 0 {
		return 1
	}
	if len(b) == 0 {
		return -1
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		an, aerr := strconv.ParseUint(a[i], 10, 64)
		bn, berr := strconv.ParseUint(b[i], 10, 64)
		switch {
		case aerr == nil && berr == nil:
			if an < bn {
				return -1
			}
			if an > bn {
				return 1
			}
		case aerr == nil:
			return -1
		case berr == nil:
			return 1
		default:
			if a[i] < b[i] {
				return -1
			}
			if a[i] > b[i] {
				return 1
			}
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	default:
		return 0
	}
}

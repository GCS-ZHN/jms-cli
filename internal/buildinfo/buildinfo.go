// Package buildinfo carries the tool identity that tunnel participants compare
// before exchanging secrets or starting operations.
package buildinfo

import (
	"fmt"
	"runtime/debug"
	"strings"
)

// Info identifies one jms build for tunnel compatibility checks. Version is
// the value reported by jms --version; Revision is the source revision when
// the build contains one. Neither field is a protocol version.
type Info struct {
	Version  string `json:"version"`
	Revision string `json:"revision,omitempty"`
}

// Current returns build information for the running executable. version is
// normally the public jms.Version value. Revision comes from Go build
// metadata when available and is never guessed from the current checkout.
func Current(version string) Info {
	info := Info{Version: version}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range bi.Settings {
			if setting.Key == "vcs.revision" {
				info.Revision = setting.Value
				break
			}
		}
	}
	return info
}

// Validate checks that required identity fields are usable for a strict
// compatibility comparison. A bare development version without a revision
// cannot establish that two independently built binaries match.
func (i Info) Validate() error {
	if strings.TrimSpace(i.Version) == "" {
		return fmt.Errorf("build version is empty")
	}
	if strings.TrimSpace(i.Revision) == "" && strings.EqualFold(strings.TrimSpace(i.Version), "dev") {
		return fmt.Errorf("development build has no verifiable revision")
	}
	return nil
}

// Equal reports whether two builds are the same tool build. It compares both
// version and revision; an empty revision does not match a known revision.
func (i Info) Equal(other Info) bool {
	return strings.TrimSpace(i.Version) == strings.TrimSpace(other.Version) &&
		strings.TrimSpace(i.Revision) == strings.TrimSpace(other.Revision) &&
		i.Validate() == nil && other.Validate() == nil
}

// String renders non-secret build identity for diagnostics.
func (i Info) String() string {
	if i.Revision == "" {
		return i.Version
	}
	return i.Version + "+" + i.Revision
}

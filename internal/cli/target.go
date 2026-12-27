package cli

import "strings"

// Target is a parsed `<asset>[@server]` command-line target.
type Target struct {
	// Asset is the asset name or address to resolve.
	Asset string
	// Server is the server alias; empty means the default server.
	Server string
}

// ParseTarget parses an `<asset>[@server]` target spec. The last "@" splits
// the asset from the server alias; a leading or trailing "@" is treated as
// part of the asset text (no server given).
//
// Examples:
//
//	ParseTarget("10.0.0.1@prod") -> Target{Asset: "10.0.0.1", Server: "prod"}
//	ParseTarget("my-host")       -> Target{Asset: "my-host"}
//	ParseTarget("@weird")        -> Target{Asset: "@weird"}
//	ParseTarget("web@")          -> Target{Asset: "web@"}
//	ParseTarget("a@b@prod")      -> Target{Asset: "a@b", Server: "prod"}
func ParseTarget(spec string) Target {
	at := strings.LastIndex(spec, "@")
	if at <= 0 || at == len(spec)-1 {
		return Target{Asset: spec}
	}
	return Target{Asset: spec[:at], Server: spec[at+1:]}
}

// parseServerArg normalizes the optional server argument of ls, which may
// carry a leading "@". An empty result means the default server.
func parseServerArg(arg string) string {
	return strings.TrimPrefix(arg, "@")
}

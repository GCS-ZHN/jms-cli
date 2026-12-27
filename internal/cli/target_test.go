package cli

import "testing"

func TestParseTarget(t *testing.T) {
	cases := []struct {
		name   string
		spec   string
		asset  string
		server string
	}{
		{name: "asset_and_server", spec: "web-01@fake", asset: "web-01", server: "fake"},
		{name: "asset_only", spec: "web-01", asset: "web-01"},
		{name: "ip_address", spec: "10.0.0.1@prod", asset: "10.0.0.1", server: "prod"},
		{name: "last_at_splits", spec: "a@b@prod", asset: "a@b", server: "prod"},
		{name: "leading_at_is_asset_text", spec: "@weird", asset: "@weird"},
		{name: "trailing_at_is_asset_text", spec: "web@", asset: "web@"},
		{name: "only_at_is_asset_text", spec: "@", asset: "@"},
		{name: "two_trailing_ats_are_asset_text", spec: "web@@", asset: "web@@"},
		{name: "leading_at_with_server", spec: "@a@prod", asset: "@a", server: "prod"},
		{name: "empty", spec: "", asset: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseTarget(tc.spec)
			if got.Asset != tc.asset || got.Server != tc.server {
				t.Errorf("ParseTarget(%q) = {Asset:%q Server:%q}, want {Asset:%q Server:%q}",
					tc.spec, got.Asset, got.Server, tc.asset, tc.server)
			}
		})
	}
}

func TestParseServerArg(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{in: "fake", want: "fake"},
		{in: "@fake", want: "fake"},
		{in: "@", want: ""},
		{in: "", want: ""},
		{in: "prod@eu", want: "prod@eu"},
	}
	for _, tc := range cases {
		if got := parseServerArg(tc.in); got != tc.want {
			t.Errorf("parseServerArg(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

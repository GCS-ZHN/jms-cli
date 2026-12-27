package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// tableRow returns the first line that starts with the left-aligned alias.
func tableRow(out, alias string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, alias+" ") {
			return line
		}
	}
	return ""
}

func TestPrintConfigListFormat(t *testing.T) {
	cfg := &config.Config{
		Default: "prod",
		Servers: map[string]config.Server{
			"prod": {
				Name: "prod", Host: "jump.example.com", Username: "alice",
				Password: "TOPSECRET-PASSWORD", OTPSecret: "TOPSECRET-OTP",
			},
			"dev": {
				Name: "dev", Host: "dev.example.com", Username: "bob",
				Password: "OTHER-SECRET",
			},
		},
	}

	var buf bytes.Buffer
	printConfigList(&buf, cfg)
	out := buf.String()

	requireContains(t, "config list", out, "Alias")
	requireContains(t, "config list", out, "Host")
	requireContains(t, "config list", out, "Username")
	requireContains(t, "config list", out, "Default")
	requireContains(t, "config list", out, "Total: 2 server(s)")

	prodRow := tableRow(out, "prod")
	if prodRow == "" {
		t.Fatalf("no row for prod:\n%s", out)
	}
	for _, want := range []string{"prod", "jump.example.com", "alice", "*"} {
		if !strings.Contains(prodRow, want) {
			t.Errorf("prod row missing %q: %q", want, prodRow)
		}
	}
	devRow := tableRow(out, "dev")
	if devRow == "" {
		t.Fatalf("no row for dev:\n%s", out)
	}
	for _, want := range []string{"dev", "dev.example.com", "bob"} {
		if !strings.Contains(devRow, want) {
			t.Errorf("dev row missing %q: %q", want, devRow)
		}
	}
	if strings.Contains(devRow, "*") {
		t.Errorf("non-default dev row carries the default marker: %q", devRow)
	}
	if strings.Index(out, "dev ") > strings.Index(out, "prod ") {
		t.Errorf("rows are not sorted by alias:\n%s", out)
	}

	// Metadata only: the table is built from a Config, but even if a caller
	// hands it resolved values they must never be printed.
	for _, secret := range []string{"TOPSECRET-PASSWORD", "TOPSECRET-OTP", "OTHER-SECRET"} {
		requireNotContains(t, "config list", out, secret)
	}
}

func TestPrintConfigListEmpty(t *testing.T) {
	var buf bytes.Buffer
	printConfigList(&buf, &config.Config{})
	out := buf.String()
	requireContains(t, "config list", out, "Total: 0 server(s)")
	if tableRow(out, "Alias") != "" && strings.Contains(out, "*") {
		t.Errorf("empty config list unexpectedly marked a default:\n%s", out)
	}
}

func TestPrintAssetsFormat(t *testing.T) {
	assets := []jumpserver.Asset{
		{Name: "web-01", Address: "10.0.0.11", Platform: "Linux", Type: "Host"},
		{Name: "db-01", Address: "10.0.0.12", Platform: "Ubuntu", Type: "Host"},
	}
	var buf bytes.Buffer
	printAssets(&buf, assets)
	out := buf.String()

	header := ""
	row := ""
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "Name"):
			header = line
		case strings.HasPrefix(line, "web-01"):
			row = line
		}
	}
	if header == "" {
		t.Fatalf("asset header missing:\n%s", out)
	}
	for _, col := range []string{"Name", "Address", "Platform", "Type"} {
		if !strings.Contains(header, col) {
			t.Errorf("asset header missing column %q: %q", col, header)
		}
	}
	if row == "" {
		t.Fatalf("asset row missing:\n%s", out)
	}
	for _, want := range []string{"web-01", "10.0.0.11", "Linux", "Host"} {
		if !strings.Contains(row, want) {
			t.Errorf("asset row missing %q: %q", want, row)
		}
	}
	requireContains(t, "assets", out, "db-01")
	requireContains(t, "assets", out, "Total: 2 asset(s)")
	if !strings.Contains(out, strings.Repeat("-", 80)) {
		t.Errorf("asset table separator missing:\n%s", out)
	}
}

func TestPrintAssetsEmpty(t *testing.T) {
	var buf bytes.Buffer
	printAssets(&buf, nil)
	if got := buf.String(); got != "No assets found.\n" {
		t.Errorf("empty asset output = %q, want %q", got, "No assets found.\n")
	}
}

func TestPrintAssetsFlattensControlCharacters(t *testing.T) {
	var buf bytes.Buffer
	printAssets(&buf, []jumpserver.Asset{
		{Name: "evil\nname", Address: "10.0.0.1\tx", Platform: "Linux\r", Type: "Host"},
	})
	out := buf.String()
	for _, raw := range []string{"evil\nname", "10.0.0.1\tx", "Linux\r"} {
		requireNotContains(t, "assets", out, raw)
	}
	requireContains(t, "assets", out, "evil name")
	requireContains(t, "assets", out, "10.0.0.1 x")
}

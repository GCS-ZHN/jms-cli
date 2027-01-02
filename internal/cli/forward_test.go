package cli

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/tunnel/runtime"
)

func TestParseForwardSpecs(t *testing.T) {
	got, err := parseForwardSpecs([]string{
		"15432:127.0.0.1:5432",
		"127.0.0.1:9000:10.0.0.20:9000",
		"[::1]:0:[2001:db8::1]:5432",
	}, 12)
	if err != nil {
		t.Fatalf("parseForwardSpecs: %v", err)
	}
	want := []struct {
		bind       string
		localPort  int
		targetHost string
		targetPort int
	}{
		{"127.0.0.1", 15432, "127.0.0.1", 5432},
		{"127.0.0.1", 9000, "10.0.0.20", 9000},
		{"::1", 0, "2001:db8::1", 5432},
	}
	if len(got) != len(want) {
		t.Fatalf("spec count = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Bind != want[i].bind || got[i].LocalPort != want[i].localPort ||
			got[i].TargetHost != want[i].targetHost || got[i].TargetPort != want[i].targetPort ||
			got[i].MaxConnections != 12 {
			t.Errorf("spec %d = %+v, want %+v with max 12", i, got[i], want[i])
		}
	}

	bad := []string{
		"",
		"8080:127.0.0.1",
		"8080:127.0.0.1:0",
		"8080:127.0.0.1:65536",
		"8080::80",
		"::1:8080:127.0.0.1:80",
		"example.com:8080:127.0.0.1:80",
		"127.0.0.1:8080:host:80\n",
		"[::1:8080:127.0.0.1:80",
	}
	for _, raw := range bad {
		if _, err := parseForwardSpecs([]string{raw}, 4); err == nil {
			t.Errorf("parseForwardSpecs(%q) succeeded, want error", raw)
		}
	}
}

func TestSplitForwardMappingPreservesBracketedIPv6(t *testing.T) {
	got, err := splitForwardMapping("[::1]:8080:[2001:db8::1]:443")
	if err != nil {
		t.Fatalf("splitForwardMapping: %v", err)
	}
	want := []string{"::1", "8080", "2001:db8::1", "443"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tokens = %q, want %q", got, want)
	}
}

func TestForwardStatusPrintsMappingTelemetryWithoutChangingIdentityFields(t *testing.T) {
	view := forwardOwnerView{
		Asset: "web", Server: "prod", Account: "@USER", Protocol: "ssh", PID: 42,
		Mappings: []forwardMappingView{{
			ForwardMapping: runtime.ForwardMapping{
				ID: "f1", Bind: "127.0.0.1", LocalPort: 8080, TargetHost: "127.0.0.1",
				TargetPort: 80, MaxConnections: 64, Active: 1,
			},
			Telemetry: &runtime.ForwardTelemetry{
				PeakActive: 3, Accepted: 5,
				Open: &runtime.LatencySummary{LastMS: 4, P50MS: 4, P95MS: 6, MaxMS: 8, Samples: 3},
				Traffic: runtime.TrafficStats{
					OutBytesPerSecond: 100, InBytesPerSecond: 50,
					OutBytesTotal: 1000, InBytesTotal: 500,
					RateWindowSeconds: 5, SampleAgeSeconds: 0.2,
				},
			},
		}},
	}
	var human strings.Builder
	if err := printForwardOwner(&human, view, true); err != nil {
		t.Fatal(err)
	}
	out := human.String()
	for _, want := range []string{
		"active=1 max=64",
		"load: peak_active=3 accepted_total=5",
		"latency: open p50=4.00ms p95=6.00ms",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("forward telemetry output missing %q:\n%s", want, out)
		}
	}

	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Mappings []map[string]json.RawMessage `json:"mappings"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Mappings) != 1 {
		t.Fatalf("JSON mappings = %s", encoded)
	}
	for _, field := range []string{"id", "active", "max_connections", "telemetry"} {
		if _, ok := decoded.Mappings[0][field]; !ok {
			t.Fatalf("JSON mapping missing %q: %s", field, encoded)
		}
	}

	legacy := forwardOwnerView{
		Asset: "web", Server: "prod", Account: "@USER", Protocol: "ssh", PID: 42,
		Mappings: []forwardMappingView{{ForwardMapping: view.Mappings[0].ForwardMapping}},
	}
	human.Reset()
	if err := printForwardOwner(&human, legacy, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(human.String(), "telemetry: unavailable (owner does not report load/latency)") {
		t.Fatalf("legacy mapping telemetry not marked unavailable:\n%s", human.String())
	}
	human.Reset()
	if err := printForwardOwner(&human, legacy, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(human.String(), "telemetry:") {
		t.Fatalf("forward up output gained a telemetry line:\n%s", human.String())
	}
}

func TestNormalizeLocalSelector(t *testing.T) {
	got, err := normalizeLocalSelector("[::1]:15432")
	if err != nil {
		t.Fatalf("normalizeLocalSelector: %v", err)
	}
	if got != "[::1]:15432" {
		t.Fatalf("selector = %q", got)
	}
	got, err = normalizeLocalSelector("localhost:15432")
	if err != nil || got != "127.0.0.1:15432" {
		t.Fatalf("localhost selector = %q, %v", got, err)
	}
	for _, raw := range []string{"", "15432", "localhost:0", "host.example:15432", "127.0.0.1:70000"} {
		if _, err := normalizeLocalSelector(raw); err == nil {
			t.Errorf("normalizeLocalSelector(%q) succeeded, want error", raw)
		}
	}
}

func TestForwardDownTargetWithoutLocalRemovesAll(t *testing.T) {
	if !removeAllForwardMappings(false, "") {
		t.Fatal("target-scoped down without --local must remove all mappings on that target")
	}
	if removeAllForwardMappings(false, "127.0.0.1:15432") {
		t.Fatal("--local selection must not remove the whole owner")
	}
	if !removeAllForwardMappings(true, "127.0.0.1:15432") {
		t.Fatal("--all must remove all mappings")
	}
}

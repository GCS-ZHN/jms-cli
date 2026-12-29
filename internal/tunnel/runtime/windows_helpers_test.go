package runtime

import (
	"strings"
	"testing"
)

const testUserSID = "S-1-5-21-1000-2000-3000-1001"

func TestTunnelPipeNaming(t *testing.T) {
	nonceA := []byte("0123456789abcdef")
	nonceB := []byte("fedcba9876543210")

	nameA, err := tunnelPipeName(nonceA)
	if err != nil {
		t.Fatalf("tunnelPipeName: %v", err)
	}
	if !strings.HasPrefix(nameA, windowsPipePrefix) {
		t.Fatalf("pipe %q is not under the local jms pipe prefix", nameA)
	}
	if strings.Contains(nameA[len(windowsPipePrefix):], `\`) || strings.Contains(nameA, "server") {
		t.Fatalf("pipe %q is not a bare local pipe name", nameA)
	}
	if err := validateTunnelPipeName(nameA); err != nil {
		t.Fatalf("validateTunnelPipeName(%q): %v", nameA, err)
	}
	if len(nameA) > windowsPipeNameMax {
		t.Fatalf("pipe name length %d exceeds %d", len(nameA), windowsPipeNameMax)
	}
	if rest := strings.TrimPrefix(nameA, windowsPipePrefix); len(rest) != 32 {
		t.Fatalf("pipe name suffix %q is not a bare 128-bit nonce", rest)
	}
	nameB, err := tunnelPipeName(nonceB)
	if err != nil {
		t.Fatalf("tunnelPipeName with second nonce: %v", err)
	}
	if nameA == nameB {
		t.Fatal("different nonces produced the same pipe name")
	}
	if strings.Contains(strings.TrimPrefix(nameA, windowsPipePrefix), "-") {
		t.Fatalf("pipe %q leaks a target-key-shaped component", nameA)
	}

	for _, tc := range []struct {
		name    string
		nonce   []byte
		wantErr bool
	}{
		{name: "short nonce", nonce: []byte("short"), wantErr: true},
		{name: "minimum nonce", nonce: make([]byte, 16), wantErr: false},
	} {
		if _, err := tunnelPipeName(tc.nonce); (err != nil) != tc.wantErr {
			t.Errorf("%s: tunnelPipeName error = %v, wantErr %v", tc.name, err, tc.wantErr)
		}
	}

	for _, bad := range []string{
		"",
		`\\.\pipe\jms-tunnel-`,
		`\\.\pipe\jms-tunnel-` + strings.Repeat("ab", 15),
		`\\.\pipe\jms-tunnel-` + strings.Repeat("ab", 16) + "0",
		`\\.\pipe\jms-tunnel-` + strings.Repeat("AB", 16),
		`\\.\pipe\jms-tunnel-` + strings.Repeat("ab", 6) + `-` + strings.Repeat("cd", 16),
		`\\server\pipe\jms-tunnel-` + strings.Repeat("ab", 16),
		`\\.\pipe\jms-tunnel-` + strings.Repeat("ab", 16) + `\x`,
	} {
		if err := validateTunnelPipeName(bad); err == nil {
			t.Errorf("validateTunnelPipeName(%q) = nil, want error", bad)
		}
	}
}

func TestIsUNCPath(t *testing.T) {
	for _, path := range []string{
		`\\server\share`,
		`\\server\share\jms`,
		`//server/share`,
		`//server/share/jms`,
		`\\.\pipe\jms`,
		`\\?\C:\jms`,
	} {
		if !isUNCPath(path) {
			t.Errorf("isUNCPath(%q) = false, want true", path)
		}
	}
	for _, path := range []string{
		``,
		`C:\Users\tester\AppData\Local\jms`,
		`C:/Users/tester/AppData/Local/jms`,
		`relative/path`,
		`\Users\tester`,
	} {
		if isUNCPath(path) {
			t.Errorf("isUNCPath(%q) = true, want false", path)
		}
	}
}

func TestReadinessPipeNaming(t *testing.T) {
	name, err := readinessPipeName([]byte("0123456789abcdef"))
	if err != nil {
		t.Fatalf("readinessPipeName: %v", err)
	}
	if !strings.HasPrefix(name, windowsReadinessPipePrefix) {
		t.Fatalf("readiness pipe %q has unexpected prefix", name)
	}
	if err := validateReadinessPipeName(name); err != nil {
		t.Fatalf("validateReadinessPipeName(%q): %v", name, err)
	}
	if err := validateTunnelPipeName(name); err == nil {
		t.Fatal("a readiness pipe name was accepted as a tunnel endpoint pipe")
	}
	if _, err := readinessPipeName([]byte("short")); err == nil {
		t.Fatal("short readiness nonce accepted")
	}
	if err := validateReadinessPipeName(`\\server\pipe\jms-tunnel-ready-` + strings.Repeat("ab", 16)); err == nil {
		t.Fatal("remote readiness pipe accepted")
	}
}

func TestWindowsEndpointNames(t *testing.T) {
	key := strings.Repeat("ab", 32)
	endpointName, lockName, err := windowsEndpointNames(key)
	if err != nil {
		t.Fatalf("windowsEndpointNames: %v", err)
	}
	if endpointName != "t-"+key+".pipe" || lockName != "t-"+key+".lock" {
		t.Fatalf("names = %q/%q", endpointName, lockName)
	}
	got, err := endpointTargetKeyFromName(endpointName)
	if err != nil || got != key {
		t.Fatalf("endpointTargetKeyFromName(%q) = %q, %v", endpointName, got, err)
	}
	for _, bad := range []string{
		"",
		"t-.pipe",
		"t-" + strings.Repeat("ab", 31) + ".pipe",
		"t-" + key + ".sock",
		"x-" + key + ".pipe",
		"t-" + strings.Repeat("zz", 32) + ".pipe",
	} {
		if _, err := endpointTargetKeyFromName(bad); err == nil {
			t.Errorf("endpointTargetKeyFromName(%q) = nil, want error", bad)
		}
	}
	for _, bad := range []string{
		strings.Repeat("ab", 31),
		strings.Repeat("zz", 32),
		key + "00",
	} {
		if _, _, err := windowsEndpointNames(bad); err == nil {
			t.Errorf("windowsEndpointNames(%q) = nil error, want error", bad)
		}
	}
}

func TestPrivateSecuritySDDL(t *testing.T) {
	pipe, err := privatePipeSDDL(testUserSID)
	if err != nil {
		t.Fatalf("privatePipeSDDL: %v", err)
	}
	if !strings.HasPrefix(pipe, "D:P(A;;GA;;;SY)(A;;GA;;;BA)") || !strings.HasSuffix(pipe, ";;;"+testUserSID+")") {
		t.Fatalf("unexpected pipe SDDL %q", pipe)
	}
	fileSDDL, err := privateFileSDDL(testUserSID, false)
	if err != nil {
		t.Fatalf("privateFileSDDL file: %v", err)
	}
	if !strings.Contains(fileSDDL, "(A;;FA;;;") || strings.Contains(fileSDDL, "OICI") {
		t.Fatalf("unexpected file SDDL %q", fileSDDL)
	}
	dirSDDL, err := privateFileSDDL(testUserSID, true)
	if err != nil {
		t.Fatalf("privateFileSDDL dir: %v", err)
	}
	if !strings.Contains(dirSDDL, "(A;OICI;FA;;;") {
		t.Fatalf("directory SDDL lacks inheritance flags: %q", dirSDDL)
	}
	for _, bad := range []string{
		"",
		"S-1-5-21-1)(A;;GA;;;WD",
		"S-1-5-21-abc",
		"S-1",
		"BA",
	} {
		if _, err := privatePipeSDDL(bad); err == nil {
			t.Errorf("privatePipeSDDL(%q) accepted invalid SID", bad)
		}
		if _, err := privateFileSDDL(bad, true); err == nil {
			t.Errorf("privateFileSDDL(%q) accepted invalid SID", bad)
		}
	}
}

func TestParseSDDLDACL(t *testing.T) {
	sddl := "O:" + testUserSID + "G:" + testUserSID +
		"D:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + testUserSID + ")" +
		"S:AI(AU;SAFA;DCLCRPCR;;;WD)"
	aces, err := parseSDDLDACL(sddl)
	if err != nil {
		t.Fatalf("parseSDDLDACL: %v", err)
	}
	if len(aces) != 3 {
		t.Fatalf("aces = %d, want 3: %+v", len(aces), aces)
	}
	if aces[0].Type != "A" || aces[0].Flags != "OICI" || aces[0].Trustee != "SY" {
		t.Fatalf("first ACE = %+v", aces[0])
	}
	if aces[2].Trustee != testUserSID {
		t.Fatalf("user ACE = %+v", aces[2])
	}

	empty, err := parseSDDLDACL("D:P")
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty DACL parse = %+v, %v; want no ACEs", empty, err)
	}
	if _, err := parseSDDLDACL("O:" + testUserSID); err == nil {
		t.Fatal("SDDL without D: accepted")
	}
	for _, bad := range []string{
		"D:P(A;;FA;;;SY",
		"D:P(A;;FA;;SY)",
		"D:P(A;OICI;FA;;;SY;extra)",
	} {
		if _, err := parseSDDLDACL(bad); err == nil {
			t.Errorf("parseSDDLDACL(%q) = nil error, want error", bad)
		}
	}
}

func TestValidatePrivateDACL(t *testing.T) {
	good := []string{
		"D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + testUserSID + ")",
		"O:" + testUserSID + "D:PAI(A;OICI;FA;;;S-1-5-18)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + testUserSID + ")",
	}
	for _, sddl := range good {
		if err := validatePrivateDACL(sddl, testUserSID); err != nil {
			t.Errorf("validatePrivateDACL(%q): %v", sddl, err)
		}
	}
	bad := []string{
		"D:P",
		"D:P(A;;FA;;;SY)(A;;FA;;;WD)",
		"D:P(A;;FA;;;SY)(A;;FA;;;AU)",
		"D:P(A;;FA;;;SY)(D;;FA;;;" + testUserSID + ")",
		"D:P(A;;FA;;;S-1-5-21-9-9-9-9)",
		"D:P(A;;FA;;;SY",
	}
	for _, sddl := range bad {
		if err := validatePrivateDACL(sddl, testUserSID); err == nil {
			t.Errorf("validatePrivateDACL(%q) = nil, want error", sddl)
		}
	}
	if err := validatePrivateDACL(good[0], "not-a-sid"); err == nil {
		t.Fatal("invalid current-user SID accepted")
	}
}

func TestValidSIDString(t *testing.T) {
	for _, sid := range []string{"S-1-5-18", "S-1-5-21-100-200-300-1001", "S-1-15-2-1"} {
		if !validSIDString(sid) {
			t.Errorf("validSIDString(%q) = false", sid)
		}
	}
	for _, sid := range []string{"", "S-1", "S-1-", "S-1-5-a", "SY", "s-1-5-18"} {
		if validSIDString(sid) {
			t.Errorf("validSIDString(%q) = true", sid)
		}
	}
}

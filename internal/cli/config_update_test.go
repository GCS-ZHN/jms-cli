package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// writeV2KeyringConfig writes a single keyring-backed v2 server and seeds the
// fake keyring entries it points at.
func writeV2KeyringConfig(h *testHarness, alias, id, host, username, password, otp string) {
	h.t.Helper()
	h.writeConfig(fmt.Sprintf(`version: 2.0
default: %s
servers:
  %s:
    id: %s
    host: %s
    username: %s
    credential_backend: keyring
`, alias, alias, id, host, username))
	if password != "" {
		h.keyring.entries[id+":password"] = password
	}
	if otp != "" {
		h.keyring.entries[id+":otp"] = otp
	}
}

func TestConfigUpdatePasswordOnlyOnLegacyConfig(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	beforeMode := h.configMode()
	const newPassword = "updated-password-value"

	code := h.runWithInput("\n\n"+newPassword+"\n"+newPassword+"\n\n",
		"config", "update", "fake", "--config", h.configPath)
	h.requireExit(code, 0)

	if h.loginCalls != 1 {
		t.Fatalf("login calls = %d, want 1 validation login", h.loginCalls)
	}
	login := h.loginServers[0]
	if login.Name != "fake" || login.Host != "fake.invalid" || login.Username != "alice" ||
		login.Password != newPassword || login.OTPSecret != "" {
		t.Errorf("validation login server = %+v, want unchanged metadata and new password", login)
	}
	if !h.configExistedAtLogin {
		t.Error("existing config disappeared before validation")
	}

	cfg := h.loadConfig()
	if cfg.Version != "2.0" {
		t.Errorf("config version = %q, want 2.0 after update of legacy file", cfg.Version)
	}
	if cfg.Default != "fake" {
		t.Errorf("default = %q, want fake preserved", cfg.Default)
	}
	updated, ok := cfg.Servers["fake"]
	if !ok {
		t.Fatal("server 'fake' disappeared after update")
	}
	if updated.Host != "fake.invalid" || updated.Username != "alice" || updated.ID == "" || updated.Backend != config.BackendAES {
		t.Errorf("updated metadata = %+v", updated)
	}
	resolved := h.resolveServerFor("fake")
	if resolved.Password != newPassword || resolved.OTPSecret != "" {
		t.Errorf("resolved server = %+v, want new password and no OTP", resolved)
	}
	if resolved.HasOTPSecret {
		t.Error("resolved server unexpectedly has an OTP secret")
	}

	raw := h.readConfig()
	requireNotContains(t, "config file", raw, newPassword)
	requireNotContains(t, "config file", raw, "secret-password-value")
	requireContains(t, "config file", raw, "enc:v1:")
	requireContains(t, "config file", raw, "credential_backend: aes")
	h.requireConfigModeUnchanged(beforeMode, 0o600)
	if h.keyring.calls() != 0 {
		t.Errorf("AES update touched the keyring: %d calls", h.keyring.calls())
	}

	out := h.out()
	requireContains(t, "stdout", out, "[OK] Server 'fake' updated")
	requireContains(t, "stdout", out, h.configPath)
	requireContains(t, "stdout", out, "Credential backend: aes")
	prompts := h.errOut()
	for _, want := range []string{
		"Host [fake.invalid]: ",
		"Username [alice]: ",
		"Password (hidden, Enter keeps current): ",
		"OTP secret (base32, hidden; Enter keeps current, '-' removes): ",
	} {
		requireContains(t, "stderr prompts", prompts, want)
	}
	requireNotContains(t, "stdout", out, newPassword)
	requireNotContains(t, "stderr", prompts, newPassword)
	requireNotContains(t, "combined", h.combined(), "secret-password-value")
	requireNotContains(t, "combined", h.combined(), "enc:v1:")
}

func TestConfigUpdateAllFieldsPreservesDefaultAndOtherServer(t *testing.T) {
	h := newHarness(t)
	h.writeConfig(twoServerConfig)
	const (
		newPassword = "two-updated-password"
		otp         = "JBSWY3DPEHPK3PXP"
	)

	code := h.runWithInput("new-two.invalid\ncarol\n"+newPassword+"\n"+newPassword+"\n"+otp+"\n",
		"config", "update", "two", "--config", h.configPath)
	h.requireExit(code, 0)

	if h.loginCalls != 1 {
		t.Fatalf("login calls = %d, want 1 validation login", h.loginCalls)
	}
	login := h.loginServers[0]
	if login.Name != "two" || login.Host != "new-two.invalid" || login.Username != "carol" ||
		login.Password != newPassword || login.OTPSecret != otp {
		t.Errorf("validation login server = %+v, want all entered fields", login)
	}

	cfg := h.loadConfig()
	if cfg.Version != "2.0" || cfg.Default != "one" {
		t.Fatalf("version/default = %q/%q, want 2.0/one", cfg.Version, cfg.Default)
	}
	updated := cfg.Servers["two"]
	if updated.Host != "new-two.invalid" || updated.Username != "carol" || updated.Backend != config.BackendAES {
		t.Errorf("updated server metadata = %+v", updated)
	}
	two := h.resolveServerFor("two")
	if two.Password != newPassword || two.OTPSecret != otp || !two.HasOTPSecret {
		t.Errorf("resolved updated server = %+v", two)
	}
	one := h.resolveServerFor("one")
	if one.Password != "pass-one-secret" || one.Host != "one.invalid" || one.Username != "u1" {
		t.Errorf("other server changed: %+v", one)
	}

	prompts := h.errOut()
	requireContains(t, "stderr prompts", prompts, "Host [two.invalid]: ")
	requireContains(t, "stderr prompts", prompts, "Username [u2]: ")
	requireNotContains(t, "combined", h.combined(), newPassword)
	requireNotContains(t, "combined", h.combined(), otp)
	requireNotContains(t, "combined", h.combined(), "pass-one-secret")
	requireNotContains(t, "combined", h.combined(), "pass-two-secret")
	requireNotContains(t, "config file", h.readConfig(), newPassword)
	requireNotContains(t, "config file", h.readConfig(), otp)
	requireNotContains(t, "config file", h.readConfig(), "pass-one-secret")
	if h.keyring.calls() != 0 {
		t.Errorf("AES update touched the keyring: %d calls", h.keyring.calls())
	}
}

func TestConfigUpdateOTPSecretSetAndClear(t *testing.T) {
	t.Run("set_otp_secret", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		const (
			password = "secret-password-value"
			otp      = "JBSWY3DPEHPK3PXP"
		)
		code := h.runWithInput("\n\n\n"+otp+"\n", "config", "update", "fake", "--config", h.configPath)
		h.requireExit(code, 0)
		login := h.loginServers[0]
		if login.Password != password || login.OTPSecret != otp {
			t.Errorf("validation login = %+v, want kept password and new OTP", login)
		}
		if got := h.resolveServerFor("fake"); got.OTPSecret != otp || !got.HasOTPSecret || got.Password != password {
			t.Errorf("resolved server = %+v, want new OTP and kept password", got)
		}
		raw := h.readConfig()
		requireContains(t, "config file", raw, "otp_secret: enc:v1:")
		requireNotContains(t, "config file", raw, otp)
		requireNotContains(t, "combined", h.combined(), otp)
		requireNotContains(t, "combined", h.combined(), password)
	})

	t.Run("clear_otp_prompts_for_manual_mfa", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.runWithInput("\n\n\nJBSWY3DPEHPK3PXP\n", "config", "update", "fake", "--config", h.configPath)
		h.requireExit(code, 0)
		if got := h.resolveServerFor("fake"); got.OTPSecret != "JBSWY3DPEHPK3PXP" {
			t.Fatalf("OTP secret was not configured: %+v", got)
		}

		h.requireMFA = true
		code = h.runWithInput("\n\n\n-\n123456\n", "config", "update", "fake", "--config", h.configPath)
		h.requireExit(code, 0)
		if h.mfaCalls != 1 || h.mfaCodeSeen != "123456" {
			t.Errorf("MFA calls = %d code = %q, want one manual MFA prompt", h.mfaCalls, h.mfaCodeSeen)
		}
		requireContains(t, "stderr", h.errOut(), "MFA verification code:")
		login := h.loginServers[len(h.loginServers)-1]
		if login.OTPSecret != "" {
			t.Errorf("validation login OTP secret = %q, want cleared", login.OTPSecret)
		}
		resolved := h.resolveServerFor("fake")
		if resolved.OTPSecret != "" || resolved.HasOTPSecret {
			t.Errorf("resolved server still has OTP secret: %+v", resolved)
		}
		if resolved.Password != "secret-password-value" {
			t.Errorf("resolved password = %q, want kept", resolved.Password)
		}
		requireNotContains(t, "config file", h.readConfig(), "otp_secret")
		requireNotContains(t, "combined", h.combined(), "JBSWY3DPEHPK3PXP")
	})
}

func TestConfigUpdateKeyringKeepsAndRotatesEntries(t *testing.T) {
	h := newHarness(t)
	const (
		oldID    = "0123456789abcdef0123456789abcdef"
		password = "old-keyring-password"
		otp      = "OLDKEYOTP"
	)
	writeV2KeyringConfig(h, "kr", oldID, "kr.invalid", "dave", password, otp)

	// Change only the host; the password and OTP secret are kept and must be
	// read from the keyring and re-staged under a fresh server id.
	code := h.runWithInput("moved.invalid\n\n\n\n", "config", "update", "kr", "--config", h.configPath)
	h.requireExit(code, 0)

	if h.loginCalls != 1 {
		t.Fatalf("login calls = %d, want 1 validation login", h.loginCalls)
	}
	login := h.loginServers[0]
	if login.Name != "kr" || login.Host != "moved.invalid" || login.Username != "dave" ||
		login.Password != password || login.OTPSecret != otp {
		t.Errorf("validation login = %+v, want kept keyring credentials and moved host", login)
	}
	cfg := h.loadConfig()
	if cfg.Version != "2.0" || cfg.Default != "kr" {
		t.Fatalf("version/default = %q/%q, want 2.0/kr", cfg.Version, cfg.Default)
	}
	newID := cfg.Servers["kr"].ID
	if newID == "" || newID == oldID {
		t.Fatalf("updated keyring id = %q, want fresh id (old %q)", newID, oldID)
	}
	if cfg.Servers["kr"].Backend != config.BackendKeyring {
		t.Errorf("updated backend = %q, want keyring preserved", cfg.Servers["kr"].Backend)
	}
	sets, _, dels := h.keyring.snapshot()
	for _, account := range sets {
		if strings.HasPrefix(account, oldID+":") {
			t.Errorf("staged keyring write used the old id: %q", account)
		}
	}
	for _, account := range dels {
		if !strings.HasPrefix(account, oldID+":") {
			t.Errorf("update deleted an account that was not the superseded record: %q", account)
		}
	}
	if got := h.keyring.entries[newID+":password"]; got != password {
		t.Errorf("new keyring password = %q, want kept password", got)
	}
	if got := h.keyring.entries[newID+":otp"]; got != otp {
		t.Errorf("new keyring OTP = %q, want kept OTP secret", got)
	}
	for account := range h.keyring.entries {
		if strings.HasPrefix(account, oldID+":") {
			t.Errorf("superseded keyring account %q was not deleted", account)
		}
	}
	resolved := h.resolveServerFor("kr")
	if resolved.Host != "moved.invalid" || resolved.Password != password || resolved.OTPSecret != otp || !resolved.HasOTPSecret {
		t.Errorf("resolved updated server = %+v", resolved)
	}
	out := h.out()
	requireContains(t, "stdout", out, "[OK] Server 'kr' updated")
	requireContains(t, "stdout", out, "Credential backend: keyring")
	requireNotContains(t, "combined", h.combined(), password)
	requireNotContains(t, "combined", h.combined(), otp)
}

func TestConfigUpdateKeyringFailureLeavesConfigUntouched(t *testing.T) {
	h := newHarness(t)
	const (
		oldID    = "0123456789abcdef0123456789abcdef"
		password = "old-keyring-password"
		otp      = "OLDKEYOTP"
	)
	writeV2KeyringConfig(h, "kr", oldID, "kr.invalid", "dave", password, otp)
	before := h.readConfig()
	beforeEntries := make(map[string]string, len(h.keyring.entries))
	for account, secret := range h.keyring.entries {
		beforeEntries[account] = secret
	}
	h.keyring.failSet = os.ErrPermission

	code := h.runWithInput("\n\nnew-keyring-pw\nnew-keyring-pw\n-\n",
		"config", "update", "kr", "--config", h.configPath)
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("failed keyring update wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	requireContains(t, "stderr", strings.ToLower(h.errOut()), "keyring")
	requireContains(t, "stderr", h.errOut(), "configuration was not updated")
	if h.loginCalls != 1 {
		t.Errorf("validation login calls = %d, want 1 before the keyring failure", h.loginCalls)
	}
	requireNotContains(t, "combined", h.combined(), "new-keyring-pw")
	requireNotContains(t, "combined", h.combined(), password)
	if got := h.readConfig(); got != before {
		t.Error("failed keyring update modified the config file")
	}
	if len(h.keyring.entries) != len(beforeEntries) {
		t.Errorf("failed keyring update changed keyring entries: %v", h.keyring.entries)
	}
	for account, want := range beforeEntries {
		if got := h.keyring.entries[account]; got != want {
			t.Errorf("keyring account %q = %q, want %q", account, got, want)
		}
	}
	resolved := h.resolveServerFor("kr")
	if resolved.Password != password || resolved.OTPSecret != otp || resolved.Backend != config.BackendKeyring {
		t.Errorf("old credentials no longer resolve: %+v", resolved)
	}
	requireNotContains(t, "config file", h.readConfig(), "enc:v1:")
}

func TestConfigUpdateKeyringRecoversMissingPassword(t *testing.T) {
	h := newHarness(t)
	const (
		oldID    = "0123456789abcdef0123456789abcdef"
		password = "old-keyring-password"
		otp      = "OLDKEYOTP"
	)
	writeV2KeyringConfig(h, "kr", oldID, "kr.invalid", "dave", password, otp)
	delete(h.keyring.entries, oldID+":password")

	const newPassword = "recovered-keyring-pw"
	code := h.runWithInput("\n\n"+newPassword+"\n"+newPassword+"\n\n",
		"config", "update", "kr", "--config", h.configPath)
	h.requireExit(code, 0)

	login := h.loginServers[0]
	if login.Password != newPassword || login.OTPSecret != otp {
		t.Errorf("validation login = %+v, want new password and kept OTP", login)
	}
	cfg := h.loadConfig()
	newID := cfg.Servers["kr"].ID
	if newID == "" || newID == oldID {
		t.Fatalf("updated keyring id = %q, want fresh id", newID)
	}
	if got := h.keyring.entries[newID+":password"]; got != newPassword {
		t.Errorf("new keyring password = %q, want recovered password", got)
	}
	if got := h.keyring.entries[newID+":otp"]; got != otp {
		t.Errorf("new keyring OTP = %q, want kept OTP", got)
	}
	if _, ok := h.keyring.entries[oldID+":otp"]; ok {
		t.Error("superseded keyring OTP entry was not deleted")
	}
	resolved := h.resolveServerFor("kr")
	if resolved.Password != newPassword || resolved.OTPSecret != otp {
		t.Errorf("resolved server = %+v", resolved)
	}
	requireNotContains(t, "combined", h.combined(), password)
	requireNotContains(t, "combined", h.combined(), newPassword)
	requireNotContains(t, "combined", h.combined(), otp)
}

func TestConfigUpdateMissingKeptKeyringPasswordFailsBeforeLogin(t *testing.T) {
	h := newHarness(t)
	const oldID = "0123456789abcdef0123456789abcdef"
	writeV2KeyringConfig(h, "kr", oldID, "kr.invalid", "dave", "old-keyring-password", "OLDKEYOTP")
	delete(h.keyring.entries, oldID+":password")
	before := h.readConfig()
	beforeEntries := len(h.keyring.entries)

	code := h.runWithInput("moved.invalid\n\n\n\n", "config", "update", "kr", "--config", h.configPath)
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("failed update wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "missing from the system keyring")
	requireContains(t, "stderr", h.errOut(), "configuration was not updated")
	requireNotContains(t, "stderr", h.errOut(), "old-keyring-password")
	if h.loginCalls != 0 {
		t.Errorf("login calls = %d, want 0 when kept credentials cannot be resolved", h.loginCalls)
	}
	if got := h.readConfig(); got != before {
		t.Error("failed update modified the config file")
	}
	if len(h.keyring.entries) != beforeEntries {
		t.Errorf("failed update changed keyring entries: %v", h.keyring.entries)
	}
}

func TestConfigUpdateRejectsConcurrentConfigChange(t *testing.T) {
	h := newHarness(t)
	h.writeConfig(twoServerConfig)
	concurrent := strings.Replace(twoServerConfig, "two.invalid", "concurrent.invalid", 1)
	h.onLogin = func() { h.writeConfig(concurrent) }
	const newPassword = "validated-new-password"

	code := h.runWithInput("\n\n"+newPassword+"\n"+newPassword+"\n\n",
		"config", "update", "two", "--config", h.configPath)
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("concurrent-change update wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "changed while validating")
	requireContains(t, "stderr", h.errOut(), "configuration was not updated")
	requireNotContains(t, "stderr", h.errOut(), newPassword)
	if h.loginCalls != 1 {
		t.Fatalf("login calls = %d, want 1 validation login", h.loginCalls)
	}
	if got := h.loginServers[0]; got.Host != "two.invalid" || got.Password != newPassword {
		t.Errorf("validation login = %+v, want the pre-concurrent snapshot", got)
	}
	// The concurrent change is preserved and the validated password was not
	// committed against the unvalidated replacement entry.
	resolved := h.resolveServerFor("two")
	if resolved.Host != "concurrent.invalid" {
		t.Errorf("host after rejected update = %q, want concurrent.invalid", resolved.Host)
	}
	if resolved.Password != "pass-two-secret" {
		t.Errorf("password after rejected update = %q, want the concurrent old password", resolved.Password)
	}
	raw := h.readConfig()
	requireContains(t, "config file", raw, "concurrent.invalid")
	requireNotContains(t, "config file", raw, newPassword)
	if got := h.loadConfig().Default; got != "one" {
		t.Errorf("default after rejected update = %q, want one", got)
	}
}

func TestConfigUpdateValidationFailureLeavesConfigUntouched(t *testing.T) {
	t.Run("login_rejected", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		before := h.readConfig()
		h.loginErr = &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"}
		const badPassword = "bad-updated-password"
		code := h.runWithInput("\n\n"+badPassword+"\n"+badPassword+"\n\n",
			"config", "update", "fake", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("failed update wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", h.errOut(), "bad credentials")
		requireContains(t, "stderr", h.errOut(), "configuration was not updated")
		if h.loginCalls != 1 {
			t.Errorf("login calls = %d, want 1 validation login", h.loginCalls)
		}
		if got := h.loginServers[0].Password; got != badPassword {
			t.Errorf("validation used password %q, want entered password", got)
		}
		if got := h.readConfig(); got != before {
			t.Error("failed validation modified the existing config file")
		}
		requireNotContains(t, "combined", h.combined(), badPassword)
		requireNotContains(t, "combined", h.combined(), "secret-password-value")
		if h.keyring.calls() != 0 {
			t.Errorf("AES validation failure touched the keyring: %d calls", h.keyring.calls())
		}
	})

	t.Run("password_mismatch", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		before := h.readConfig()
		code := h.runWithInput("\n\npw-one\npw-two\n", "config", "update", "fake", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("mismatched update wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "do not match")
		if h.loginCalls != 0 {
			t.Errorf("mismatched password triggered %d login calls", h.loginCalls)
		}
		if got := h.readConfig(); got != before {
			t.Error("mismatched password modified the existing config file")
		}
		requireNotContains(t, "combined", h.combined(), "pw-one")
		requireNotContains(t, "combined", h.combined(), "pw-two")
	})

	t.Run("input_ends_mid_prompts", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		before := h.readConfig()
		code := h.runWithInput("\n", "config", "update", "fake", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("incomplete update wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "input ended")
		if h.loginCalls != 0 {
			t.Errorf("incomplete input triggered %d login calls", h.loginCalls)
		}
		if got := h.readConfig(); got != before {
			t.Error("incomplete input modified the existing config file")
		}
	})

	t.Run("mfa_failure_saves_nothing", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		before := h.readConfig()
		h.requireMFA = true
		code := h.runWithInput("\n\n\n\n\n", "config", "update", "fake", "--config", h.configPath)
		h.requireExit(code, 1)
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "mfa")
		requireContains(t, "stderr", h.errOut(), "configuration was not updated")
		if got := h.readConfig(); got != before {
			t.Error("MFA failure modified the existing config file")
		}
	})
}

func TestConfigUpdateUnknownAliasAndUsageErrors(t *testing.T) {
	t.Run("unknown_alias_errors_before_prompting", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(twoServerConfig)
		before := h.readConfig()
		code := h.runWithInput("y\n", "config", "update", "nosuch", "--config", h.configPath)
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("unknown alias wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "not found")
		requireContains(t, "stderr", h.errOut(), "one, two")
		requireNotContains(t, "stderr", h.errOut(), "Host [")
		if h.loginCalls != 0 || h.keyring.calls() != 0 {
			t.Errorf("unknown alias touched server/keyring: login=%d keyring=%d", h.loginCalls, h.keyring.calls())
		}
		if got := h.readConfig(); got != before {
			t.Error("unknown alias modified the config file")
		}
	})

	t.Run("missing_and_malformed_config", func(t *testing.T) {
		for _, body := range []string{"", "version: 1.0\nservers: [this is: not valid yaml\n"} {
			h := newHarness(t)
			if body != "" {
				h.writeConfig(body)
			}
			before := ""
			if body != "" {
				before = h.readConfig()
			}
			code := h.runWithInput("changed.invalid\n", "config", "update", "x", "--config", h.configPath)
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("invalid config update wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireNotContains(t, "stderr", h.errOut(), "Host [")
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if h.loginCalls != 0 {
				t.Errorf("invalid config triggered %d login calls", h.loginCalls)
			}
			if body == "" {
				if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
					t.Error("missing config update created the config file")
				}
			} else if got := h.readConfig(); got != before {
				t.Error("malformed config was overwritten")
			}
		}
	})

	t.Run("alias_argument_validation", func(t *testing.T) {
		cases := [][]string{
			{"config", "update"},
			{"config", "update", ""},
			{"config", "update", "a", "b"},
		}
		for _, args := range cases {
			h := newHarness(t)
			h.writeDefaultConfig()
			before := h.readConfig()
			full := append(append([]string{}, args...), "--config", h.configPath)
			code := h.runWithInput("y\n", full...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("%v wrote to stdout: %q", args, h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireNotContains(t, "stderr", h.errOut(), "Host [")
			if h.loginCalls != 0 {
				t.Errorf("%v triggered a login attempt", args)
			}
			if got := h.readConfig(); got != before {
				t.Errorf("%v modified the config file", args)
			}
		}
	})

	t.Run("no_command_specific_flags", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("config", "update", "fake", "--not-a-flag", "--config", h.configPath)
		h.requireExit(code, 2)
		requireContains(t, "stderr", h.errOut(), "unknown flag")
		requireNotContains(t, "stderr", h.errOut(), "Host [")
		if h.loginCalls != 0 {
			t.Error("unknown flag triggered a login attempt")
		}
	})
}

func TestConfigUpdateHelp(t *testing.T) {
	h := newHarness(t)
	code := h.run("config", "update", "--help")
	h.requireExit(code, 0)
	out := h.out()
	for _, want := range []string{
		"update <alias>", "host", "username", "password", "OTP", "Enter",
		"credential backend", "Usage:",
	} {
		requireContains(t, "config update help", out, want)
	}
	requireNotContains(t, "config update help", out, "--config")
	if h.errOut() != "" {
		t.Errorf("config update help wrote to stderr: %q", h.errOut())
	}
	if h.loginCalls != 0 || h.keyring.calls() != 0 {
		t.Error("config update help touched the keyring or the server")
	}
}

func TestConfigUpdateNoSecretsInDebugOutput(t *testing.T) {
	h := newHarness(t)
	h.writeDefaultConfig()
	const (
		newPassword = "debug-updated-password"
		otp         = "JBSWY3DPEHPK3PXP"
	)
	code := h.runWithInput("\nnew-user\n"+newPassword+"\n"+newPassword+"\n"+otp+"\n",
		"-l", "debug", "config", "update", "fake", "--config", h.configPath)
	h.requireExit(code, 0)
	combined := h.combined()
	for _, secret := range []string{newPassword, otp, "secret-password-value"} {
		requireNotContains(t, "combined", combined, secret)
	}
	requireNotContains(t, "combined", combined, "enc:v1:")
	requireNotContains(t, "config file", h.readConfig(), newPassword)
	requireNotContains(t, "config file", h.readConfig(), otp)
}

func TestConfigUpdateConfigModeAndAtomicWrite(t *testing.T) {
	h := newHarness(t)
	h.writeConfig(twoServerConfig)
	beforeMode := h.configMode()
	code := h.runWithInput("\n\nnewpw\nnewpw\n\n",
		"config", "update", "one", "--config", h.configPath)
	h.requireExit(code, 0)
	h.requireConfigModeUnchanged(beforeMode, 0o600)
	entries, err := os.ReadDir(filepath.Dir(h.configPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".config-") {
			t.Errorf("leftover temporary file %q", entry.Name())
		}
	}
}

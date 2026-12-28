package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/config"
	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

// addInput returns scripted answers for config add: host, username, password,
// confirmation and OTP secret.
func addInput(host, username, password, otp string) string {
	return host + "\n" + username + "\n" + password + "\n" + password + "\n" + otp + "\n"
}

func TestConfigList(t *testing.T) {
	h := newHarness(t)
	h.writeConfig(twoServerConfig)
	before := h.readConfig()
	beforeMode := h.configMode()

	code := h.run("config", "list", "--config", h.configPath)
	h.requireExit(code, 0)

	out := h.out()
	for _, want := range []string{"Alias", "Host", "Username", "Default", "Total: 2 server(s)"} {
		requireContains(t, "config list", out, want)
	}
	oneRow := tableRow(out, "one")
	if oneRow == "" {
		t.Fatalf("no row for 'one':\n%s", out)
	}
	for _, want := range []string{"one.invalid", "u1", "*"} {
		requireContains(t, "one row", oneRow, want)
	}
	twoRow := tableRow(out, "two")
	if twoRow == "" {
		t.Fatalf("no row for 'two':\n%s", out)
	}
	for _, want := range []string{"two.invalid", "u2"} {
		requireContains(t, "two row", twoRow, want)
	}
	requireNotContains(t, "two row", twoRow, "*")

	// Metadata only: no secrets, no keyring access, no file mutation.
	for _, secret := range []string{"pass-one-secret", "pass-two-secret"} {
		requireNotContains(t, "stdout", out, secret)
		requireNotContains(t, "stderr", h.errOut(), secret)
	}
	if h.keyring.calls() != 0 {
		t.Errorf("config list touched the keyring: %d calls", h.keyring.calls())
	}
	if h.loginCalls != 0 {
		t.Errorf("config list logged in: %d calls", h.loginCalls)
	}
	if got := h.readConfig(); got != before {
		t.Error("config list mutated the config file")
	}
	if got := h.configMode(); got != beforeMode || got != 0o600 {
		t.Errorf("config mode after list = %o, want 0600 unchanged", got)
	}
}

func TestConfigListMetadataOnlyForKeyringServer(t *testing.T) {
	h := newHarness(t)
	h.writeConfig(`version: 2.0
default: kr
servers:
  kr:
    id: 0123456789abcdef0123456789abcdef
    host: kr.invalid
    username: dave
    credential_backend: keyring
`)
	before := h.readConfig()

	code := h.run("config", "list", "--config", h.configPath)
	h.requireExit(code, 0)

	out := h.out()
	for _, want := range []string{"kr", "kr.invalid", "dave", "*", "Total: 1 server(s)"} {
		requireContains(t, "config list", out, want)
	}
	if h.keyring.calls() != 0 {
		t.Errorf("config list resolved keyring credentials: %d keyring calls", h.keyring.calls())
	}
	if h.loginCalls != 0 {
		t.Errorf("config list logged in: %d calls", h.loginCalls)
	}
	if got := h.readConfig(); got != before {
		t.Error("config list rewrote the config file")
	}
	if got := h.configMode(); got != 0o600 {
		t.Errorf("config mode after list = %o, want 0600", got)
	}
}

func TestConfigMissingAndMalformed(t *testing.T) {
	t.Run("missing_config_commands_fail_cleanly", func(t *testing.T) {
		commands := [][]string{
			{"config", "list"},
			{"config", "remove", "x", "-y"},
			{"config", "set-default", "x"},
			{"config", "migrate", "--credential-backend", "aes"},
		}
		for _, args := range commands {
			h := newHarness(t)
			full := append(append([]string{}, args...), "--config", h.configPath)
			code := h.run(full...)
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("%v wrote to stdout: %q", args, h.out())
			}
			requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			requireNotContains(t, "stderr", h.errOut(), "goroutine ")
			if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
				t.Errorf("%v created the missing config file", args)
			}
		}
	})

	t.Run("malformed_config_is_not_overwritten", func(t *testing.T) {
		bad := "version: 1.0\nservers: [this is: not valid yaml\n"
		for _, args := range [][]string{{"config", "list"}, {"config", "migrate", "--credential-backend", "aes"}} {
			h := newHarness(t)
			h.writeConfig(bad)
			full := append(append([]string{}, args...), "--config", h.configPath)
			code := h.run(full...)
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("%v wrote to stdout: %q", args, h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if got := h.readConfig(); got != bad {
				t.Errorf("%v overwrote the malformed config", args)
			}
		}
	})
}

func TestConfigAddAES(t *testing.T) {
	h := newHarness(t)
	h.session.assets = testAssets()
	const (
		password = "s3cret-pw-123"
		otp      = ""
	)
	h.input = strings.NewReader(addInput("jump.example.com", "alice", password, otp))

	code := h.run("config", "add", "prod", "--config", h.configPath,
		"--credential-backend", "aes", "--set-default")
	h.requireExit(code, 0)

	// Validation happens before anything is written.
	if h.loginCalls != 1 {
		t.Fatalf("login calls = %d, want 1 validation login", h.loginCalls)
	}
	if h.configExistedAtLogin {
		t.Error("config file existed when Login ran; validation must precede saving")
	}
	loginServer := h.loginServers[0]
	if loginServer.Name != "prod" || loginServer.Host != "jump.example.com" ||
		loginServer.Username != "alice" || loginServer.Password != password || loginServer.OTPSecret != otp {
		t.Errorf("validation login server = %+v, want entered host/username/password", loginServer)
	}
	if h.lastLoginOpts.MFA == nil {
		t.Error("login was not given an MFA prompt callback")
	}

	out := h.out()
	requireContains(t, "stdout", out, "prod")
	requireContains(t, "stdout", out, h.configPath)
	requireContains(t, "stdout", out, "aes")
	requireContains(t, "stdout", out, "set as default server")
	for _, prompt := range []string{"Host", "Username", "Password", "Confirm password", "OTP secret"} {
		requireContains(t, "stderr prompts", h.errOut(), prompt)
	}
	requireNotContains(t, "stdout", out, password)
	requireNotContains(t, "stderr", h.errOut(), password)
	requireNotContains(t, "combined", h.combined(), "enc:v1:")

	// Saved file: v2, AES, 0600, no plaintext secret.
	raw := h.readConfig()
	requireContains(t, "config file", raw, "credential_backend: aes")
	requireContains(t, "config file", raw, "enc:v1:")
	requireContains(t, "config file", raw, "password: enc:v1:")
	requireNotContains(t, "config file", raw, password)
	requireNotContains(t, "config file", raw, "otp_secret")
	if got := h.configMode(); got != 0o600 {
		t.Errorf("config mode after add = %o, want 0600", got)
	}

	cfg := h.loadConfig()
	if cfg.Version != "2.0" {
		t.Errorf("config version = %q, want 2.0", cfg.Version)
	}
	if cfg.Default != "prod" {
		t.Errorf("default = %q, want prod (--set-default)", cfg.Default)
	}
	saved, ok := cfg.Servers["prod"]
	if !ok {
		t.Fatal("server 'prod' was not saved")
	}
	if saved.ID == "" {
		t.Error("saved server has no opaque id")
	}
	if saved.Backend != config.BackendAES {
		t.Errorf("saved backend = %q, want aes", saved.Backend)
	}
	// Load is metadata-only, so it must not surface the ciphertext or secret.
	if saved.Password != "" || saved.OTPSecret != "" {
		t.Errorf("metadata Load surfaced secrets: password=%q otp=%q", saved.Password, saved.OTPSecret)
	}
	if saved.HasOTPSecret {
		t.Error("empty OTP prompt was recorded as a configured OTP secret")
	}
	if h.keyring.calls() != 0 {
		t.Errorf("explicit aes add touched the keyring: %d calls", h.keyring.calls())
	}

	// The saved config is usable and decrypts back to the entered password.
	resolved := h.resolveServerFor("prod")
	if resolved.Password != password {
		t.Errorf("resolved password = %q, want entered password", resolved.Password)
	}
	if resolved.OTPSecret != "" {
		t.Errorf("resolved OTP secret = %q, want empty", resolved.OTPSecret)
	}

	// ls uses the config saved by add. The v2 AES store decrypts without the
	// keyring.
	code = h.run("ls", "--config", h.configPath)
	h.requireExit(code, 0)
	requireContains(t, "ls stdout", h.out(), "web-01")
	if h.loginCalls != 2 {
		t.Errorf("login calls after ls = %d, want 2", h.loginCalls)
	}
	if h.loginServers[1].Password != password {
		t.Error("ls logged in with a password other than the saved one")
	}
	if h.keyring.calls() != 0 {
		t.Errorf("ls on an AES config touched the keyring: %d calls", h.keyring.calls())
	}

	// config list marks the saved server as default.
	code = h.run("config", "list", "--config", h.configPath)
	h.requireExit(code, 0)
	row := tableRow(h.out(), "prod")
	requireContains(t, "list row", row, "*")
	requireContains(t, "list row", row, "jump.example.com")
	requireContains(t, "list row", row, "alice")
	requireNotContains(t, "list stdout", h.out(), password)
}

func TestConfigAddFirstServerBecomesDefault(t *testing.T) {
	h := newHarness(t)
	h.input = strings.NewReader(addInput("one.invalid", "u1", "pw-one", ""))
	code := h.run("config", "add", "one", "--config", h.configPath, "--credential-backend", "aes")
	h.requireExit(code, 0)
	requireNotContains(t, "stdout", h.out(), "set as default")
	if got := h.loadConfig().Default; got != "one" {
		t.Errorf("default after first add = %q, want one", got)
	}

	h.input = strings.NewReader(addInput("two.invalid", "u2", "pw-two", ""))
	code = h.run("config", "add", "two", "--config", h.configPath, "--credential-backend", "aes")
	h.requireExit(code, 0)
	if got := h.loadConfig().Default; got != "one" {
		t.Errorf("default after second add without --set-default = %q, want one", got)
	}

	h.input = strings.NewReader(addInput("two.invalid", "u2", "pw-two-new", ""))
	code = h.run("config", "add", "two", "--config", h.configPath, "--credential-backend", "aes", "--set-default")
	h.requireExit(code, 0)
	if got := h.loadConfig().Default; got != "two" {
		t.Errorf("default after --set-default = %q, want two", got)
	}
	if got := h.resolveServerFor("two").Password; got != "pw-two-new" {
		t.Errorf("updated password = %q, want pw-two-new", got)
	}
}

func TestConfigAddOTPSecret(t *testing.T) {
	h := newHarness(t)
	const (
		password = "pw-with-otp-secret"
		otp      = "JBSWY3DPEHPK3PXP"
	)
	h.input = strings.NewReader(addInput("jump.example.com", "alice", password, otp))

	code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "aes")
	h.requireExit(code, 0)

	if h.loginServers[0].OTPSecret != otp {
		t.Errorf("validation login OTP secret = %q, want the entered secret", h.loginServers[0].OTPSecret)
	}
	raw := h.readConfig()
	requireNotContains(t, "config file", raw, otp)
	requireNotContains(t, "config file", raw, password)
	requireContains(t, "config file", raw, "otp_secret: enc:v1:")
	requireNotContains(t, "combined", h.combined(), otp)
	if got := h.resolveServerFor("prod").OTPSecret; got != otp {
		t.Errorf("resolved OTP secret = %q, want entered secret", got)
	}
}

func TestConfigAddValidationErrors(t *testing.T) {
	cases := []struct {
		name       string
		input      string
		loginErr   error
		wantErr    string
		wantLogins int
	}{
		{
			name:    "password_mismatch",
			input:   "jump.example.com\nalice\npass-one\npass-two\n",
			wantErr: "do not match",
		},
		{
			name:    "empty_host",
			input:   "\n",
			wantErr: "host is required",
		},
		{
			name:    "empty_username",
			input:   "jump.example.com\n\n",
			wantErr: "username is required",
		},
		{
			name:    "empty_password",
			input:   "jump.example.com\nalice\n\n",
			wantErr: "password is required",
		},
		{
			name:    "input_ends_mid_prompts",
			input:   "jump.example.com\nalice\n",
			wantErr: "input ended",
		},
		{
			name:       "login_rejected",
			input:      "jump.example.com\nalice\nbad-password\nbad-password\n\n",
			loginErr:   &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"},
			wantErr:    "bad credentials",
			wantLogins: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.loginErr = tc.loginErr
			h.input = strings.NewReader(tc.input)
			code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "aes")
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("failed config add wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireContains(t, "stderr", h.errOut(), tc.wantErr)
			requireNotContains(t, "stderr", h.errOut(), "panic:")
			if h.loginCalls != tc.wantLogins {
				t.Errorf("login calls = %d, want %d", h.loginCalls, tc.wantLogins)
			}
			if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
				t.Error("failed config add created the config file")
			}
			for _, secret := range []string{"pass-one", "pass-two", "bad-password"} {
				requireNotContains(t, "combined", h.combined(), secret)
			}
		})
	}

	t.Run("login_failure_does_not_touch_existing_config", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		before := h.readConfig()
		h.loginErr = &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"}
		h.input = strings.NewReader(addInput("jump.example.com", "alice", "bad-password", ""))
		code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "aes")
		h.requireExit(code, 1)
		requireContains(t, "stderr", h.errOut(), "bad credentials")
		requireContains(t, "stderr", h.errOut(), "configuration was not saved")
		if got := h.readConfig(); got != before {
			t.Error("failed validation modified the existing config file")
		}
	})

	t.Run("invalid_backend_is_usage_error_before_prompts", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "bogus")
		h.requireExit(code, 2)
		if h.out() != "" {
			t.Errorf("invalid backend wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "invalid credential backend")
		requireNotContains(t, "stderr", h.errOut(), "Password:")
		if h.loginCalls != 0 {
			t.Error("invalid backend triggered a login attempt")
		}
	})

	t.Run("alias_argument_validation", func(t *testing.T) {
		cases := [][]string{
			{"config", "add"},
			{"config", "add", ""},
			{"config", "add", "a", "b"},
		}
		for _, args := range cases {
			h := newHarness(t)
			full := append(append([]string{}, args...), "--config", h.configPath)
			code := h.run(full...)
			h.requireExit(code, 2)
			if h.out() != "" {
				t.Errorf("%v wrote to stdout: %q", args, h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireNotContains(t, "stderr", h.errOut(), "Password:")
			if h.loginCalls != 0 {
				t.Errorf("%v triggered a login attempt", args)
			}
		}
	})
}

func TestConfigAddMFA(t *testing.T) {
	t.Run("prompts_for_code_during_validation", func(t *testing.T) {
		h := newHarness(t)
		h.requireMFA = true
		// host, username, password, confirmation, empty OTP secret, MFA code.
		h.input = strings.NewReader("jump.example.com\nalice\npw-mfa\npw-mfa\n\n123456\n")
		code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "aes")
		h.requireExit(code, 0)
		if h.mfaCalls != 1 || h.mfaCodeSeen != "123456" {
			t.Errorf("MFA callback calls = %d code = %q, want one call with 123456", h.mfaCalls, h.mfaCodeSeen)
		}
		requireContains(t, "stderr", h.errOut(), "MFA verification code:")
		requireNotContains(t, "combined", h.combined(), "123456")
		requireNotContains(t, "combined", h.combined(), "pw-mfa")
		if got := h.resolveServerFor("prod").Password; got != "pw-mfa" {
			t.Errorf("saved password = %q, want pw-mfa", got)
		}
	})

	t.Run("missing_mfa_code_saves_nothing", func(t *testing.T) {
		h := newHarness(t)
		h.requireMFA = true
		h.input = strings.NewReader("jump.example.com\nalice\npw-mfa\npw-mfa\n\n")
		code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "aes")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("MFA failure wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "mfa")
		requireNotContains(t, "stderr", h.errOut(), "pw-mfa")
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("MFA failure still saved a config file")
		}
	})
}

func TestConfigAddKeyring(t *testing.T) {
	const password = "keyring-pw-secret"

	h := newHarness(t)
	h.session.assets = testAssets()
	h.input = strings.NewReader(addInput("jump.example.com", "alice", password, ""))
	code := h.run("config", "add", "kr", "--config", h.configPath, "--credential-backend", "keyring")
	h.requireExit(code, 0)

	requireContains(t, "stdout", h.out(), "keyring")
	requireContains(t, "stdout", h.out(), h.configPath)
	requireNotContains(t, "combined", h.combined(), password)
	requireNotContains(t, "combined", h.combined(), "enc:v1:")

	raw := h.readConfig()
	requireContains(t, "config file", raw, "credential_backend: keyring")
	requireNotContains(t, "config file", raw, password)
	requireNotContains(t, "config file", raw, "password")
	requireNotContains(t, "config file", raw, "otp_secret")

	cfg := h.loadConfig()
	saved := cfg.Servers["kr"]
	if saved.ID == "" {
		t.Fatal("keyring-backed server has no opaque id")
	}
	sets, _, _ := h.keyring.snapshot()
	wantAccount := saved.ID + ":password"
	if len(sets) != 1 || sets[0] != wantAccount {
		t.Errorf("keyring Set accounts = %v, want [%s]", sets, wantAccount)
	}
	if got := h.keyring.entries[wantAccount]; got != password {
		t.Errorf("keyring password entry = %q, want entered password", got)
	}
	if h.configMode() != 0o600 {
		t.Errorf("config mode after keyring add = %o, want 0600", h.configMode())
	}

	// config list stays metadata-only: it must not read keyring secrets.
	callsBeforeList := h.keyring.calls()
	code = h.run("config", "list", "--config", h.configPath)
	h.requireExit(code, 0)
	requireContains(t, "list stdout", h.out(), "kr")
	if h.keyring.calls() != callsBeforeList {
		t.Errorf("config list touched the keyring (%d -> %d calls)", callsBeforeList, h.keyring.calls())
	}

	// ls resolves the password through the (fake) keyring.
	code = h.run("ls", "--config", h.configPath)
	h.requireExit(code, 0)
	requireContains(t, "ls stdout", h.out(), "web-01")
	if h.loginCalls != 2 || h.loginServers[1].Password != password {
		t.Errorf("ls login used the wrong password (calls=%d servers=%+v)", h.loginCalls, h.loginServers)
	}

	// remove best-effort deletes the keyring entry.
	code = h.run("config", "remove", "kr", "-y", "--config", h.configPath)
	h.requireExit(code, 0)
	_, _, dels := h.keyring.snapshot()
	foundPasswordDelete := false
	for _, account := range dels {
		if account == wantAccount {
			foundPasswordDelete = true
		}
	}
	if !foundPasswordDelete {
		t.Errorf("keyring Delete accounts = %v, want %q among them", dels, wantAccount)
	}
	if _, ok := h.keyring.entries[wantAccount]; ok {
		t.Error("keyring entry still present after config remove")
	}
	if _, ok := h.loadConfig().Servers["kr"]; ok {
		t.Error("server still configured after config remove")
	}
	requireNotContains(t, "combined", h.combined(), password)
}

func TestConfigAddKeyringAutoFallback(t *testing.T) {
	const password = "fallback-pw-secret"
	h := newHarness(t)
	h.keyring.failSet = os.ErrPermission
	h.input = strings.NewReader(addInput("jump.example.com", "alice", password, ""))

	code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "auto")
	h.requireExit(code, 0)

	requireContains(t, "stdout", h.out(), "aes")
	requireContains(t, "stdout", h.out(), h.configPath)
	requireContains(t, "stderr", h.errOut(), "Warning:")
	requireContains(t, "stderr", h.errOut(), "keyring")
	requireContains(t, "stderr", h.errOut(), "AES")
	requireNotContains(t, "combined", h.combined(), password)
	requireNotContains(t, "combined", h.combined(), "enc:v1:")

	raw := h.readConfig()
	requireContains(t, "config file", raw, "credential_backend: aes")
	requireContains(t, "config file", raw, "enc:v1:")
	requireNotContains(t, "config file", raw, password)

	cfg := h.loadConfig()
	if got := cfg.Servers["prod"].Backend; got != config.BackendAES {
		t.Errorf("persisted backend = %q, want aes after keyring fallback", got)
	}
	if got := h.resolveServerFor("prod").Password; got != password {
		t.Errorf("resolved password = %q, want entered password", got)
	}
	if sets, _, _ := h.keyring.snapshot(); len(sets) != 1 {
		t.Errorf("keyring Set attempts = %d, want 1 before falling back", len(sets))
	}
}

func TestConfigAddKeyringExplicitFailure(t *testing.T) {
	const password = "explicit-keyring-pw"

	t.Run("existing_config_is_untouched", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		before := h.readConfig()
		h.keyring.failSet = os.ErrPermission
		h.input = strings.NewReader(addInput("jump.example.com", "alice", password, ""))

		code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "keyring")
		h.requireExit(code, 1)
		if h.out() != "" {
			t.Errorf("failed keyring save wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "Error:")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "keyring")
		requireNotContains(t, "combined", h.combined(), password)
		if got := h.readConfig(); got != before {
			t.Error("failed explicit keyring add modified the config file")
		}
		if _, ok := h.loadConfig().Servers["prod"]; ok {
			t.Error("failed explicit keyring add saved the server")
		}
	})

	t.Run("no_config_file_is_created", func(t *testing.T) {
		h := newHarness(t)
		h.keyring.failSet = os.ErrPermission
		h.input = strings.NewReader(addInput("jump.example.com", "alice", password, ""))
		code := h.run("config", "add", "prod", "--config", h.configPath, "--credential-backend", "keyring")
		h.requireExit(code, 1)
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "keyring")
		if _, err := os.Stat(h.configPath); !os.IsNotExist(err) {
			t.Error("failed explicit keyring add created a config file")
		}
	})
}

func TestConfigSetDefaultAndRemove(t *testing.T) {
	h := newHarness(t)
	h.writeConfig(twoServerConfig)

	code := h.run("config", "set-default", "two", "--config", h.configPath)
	h.requireExit(code, 0)
	requireContains(t, "stdout", h.out(), "[OK]")
	requireContains(t, "stdout", h.out(), "two")
	cfg := h.loadConfig()
	if cfg.Default != "two" {
		t.Errorf("default = %q, want two", cfg.Default)
	}
	if cfg.Version != "1.0" {
		t.Errorf("set-default changed schema version to %q; metadata-only change should keep v1", cfg.Version)
	}
	if got := h.resolveServerFor("one").Password; got != "pass-one-secret" {
		t.Errorf("one password after set-default = %q, want unchanged", got)
	}
	if got := h.resolveServerFor("two").Password; got != "pass-two-secret" {
		t.Errorf("two password after set-default = %q, want unchanged", got)
	}
	if h.configMode() != 0o600 {
		t.Errorf("config mode after set-default = %o, want 0600", h.configMode())
	}
	requireNotContains(t, "combined", h.combined(), "pass-one-secret")
	requireNotContains(t, "combined", h.combined(), "pass-two-secret")

	listCode := h.run("config", "list", "--config", h.configPath)
	h.requireExit(listCode, 0)
	twoRow := tableRow(h.out(), "two")
	requireContains(t, "two row", twoRow, "*")
	requireNotContains(t, "one row", tableRow(h.out(), "one"), "*")

	code = h.run("config", "remove", "one", "-y", "--config", h.configPath)
	h.requireExit(code, 0)
	requireContains(t, "stdout", h.out(), "[OK]")
	requireContains(t, "stdout", h.out(), "removed")
	cfg = h.loadConfig()
	if _, ok := cfg.Servers["one"]; ok {
		t.Error("server 'one' still configured after remove")
	}
	if _, ok := cfg.Servers["two"]; !ok {
		t.Error("server 'two' disappeared after removing 'one'")
	}
	if got := h.resolveServerFor("two").Password; got != "pass-two-secret" {
		t.Errorf("two password after remove = %q, want preserved", got)
	}
	if h.configMode() != 0o600 {
		t.Errorf("config mode after remove = %o, want 0600", h.configMode())
	}
	if h.keyring.calls() != 0 {
		t.Errorf("remove on v1 config touched the keyring: %d calls", h.keyring.calls())
	}
	requireNotContains(t, "combined", h.combined(), "pass-two-secret")

	// Unknown alias is a clean runtime error and leaves the file intact.
	before := h.readConfig()
	code = h.run("config", "remove", "nosuch", "-y", "--config", h.configPath)
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("unknown remove wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
	requireNotContains(t, "stderr", h.errOut(), "panic:")
	if got := h.readConfig(); got != before {
		t.Error("failed remove modified the config file")
	}
}

func TestConfigRemoveConfirmation(t *testing.T) {
	t.Run("declined", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(twoServerConfig)
		before := h.readConfig()
		h.input = strings.NewReader("n\n")
		code := h.run("config", "remove", "one", "--config", h.configPath)
		h.requireExit(code, 1)
		requireContains(t, "stderr", h.errOut(), "Remove server 'one'?")
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "aborted")
		if got := h.readConfig(); got != before {
			t.Error("declined remove modified the config file")
		}
		if _, ok := h.loadConfig().Servers["one"]; !ok {
			t.Error("declined remove removed the server")
		}
	})

	t.Run("accepted", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(twoServerConfig)
		h.input = strings.NewReader("yes\n")
		code := h.run("config", "remove", "one", "--config", h.configPath)
		h.requireExit(code, 0)
		requireContains(t, "stderr", h.errOut(), "Remove server 'one'?")
		if _, ok := h.loadConfig().Servers["one"]; ok {
			t.Error("confirmed remove left the server configured")
		}
		requireNotContains(t, "combined", h.combined(), "pass-one-secret")
	})

	t.Run("unknown_alias_errors_before_prompting", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(twoServerConfig)
		before := h.readConfig()
		h.input = strings.NewReader("y\n")
		code := h.run("config", "remove", "nosuch", "--config", h.configPath)
		h.requireExit(code, 1)
		requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
		requireNotContains(t, "stderr", h.errOut(), "Remove server")
		if got := h.readConfig(); got != before {
			t.Error("remove of unknown alias modified the config file")
		}
	})

	t.Run("unknown_alias_without_yes", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(twoServerConfig)
		before := h.readConfig()
		code := h.run("config", "remove", "nosuch", "-y", "--config", h.configPath)
		h.requireExit(code, 1)
		requireContains(t, "stderr", h.errOut(), "not found")
		if got := h.readConfig(); got != before {
			t.Error("failed remove modified the config file")
		}
	})
}

func TestConfigSetDefaultErrors(t *testing.T) {
	h := newHarness(t)
	h.writeConfig(twoServerConfig)
	before := h.readConfig()
	code := h.run("config", "set-default", "nosuch", "--config", h.configPath)
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("unknown set-default wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", h.errOut(), "Error:")
	requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
	if got := h.readConfig(); got != before {
		t.Error("failed set-default modified the config file")
	}
	if h.keyring.calls() != 0 {
		t.Errorf("set-default touched the keyring: %d calls", h.keyring.calls())
	}

	code = h.run("config", "set-default", "--config", h.configPath)
	h.requireExit(code, 2)
	requireContains(t, "stderr", h.errOut(), "exactly one server alias")
}

func TestConfigMigrate(t *testing.T) {
	t.Run("v1_to_aes", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(twoServerConfig)

		code := h.run("config", "migrate", "--config", h.configPath, "--credential-backend", "aes")
		h.requireExit(code, 0)
		requireContains(t, "stdout", h.out(), "[OK]")
		requireContains(t, "stdout", h.out(), h.configPath)
		requireNotContains(t, "combined", h.combined(), "pass-one-secret")
		requireNotContains(t, "combined", h.combined(), "pass-two-secret")
		requireNotContains(t, "combined", h.combined(), "enc:v1:")

		raw := h.readConfig()
		requireNotContains(t, "config file", raw, "pass-one-secret")
		requireNotContains(t, "config file", raw, "pass-two-secret")
		requireContains(t, "config file", raw, "enc:v1:")
		if h.configMode() != 0o600 {
			t.Errorf("config mode after migrate = %o, want 0600", h.configMode())
		}

		cfg := h.loadConfig()
		if cfg.Version != "2.0" {
			t.Errorf("version after migrate = %q, want 2.0", cfg.Version)
		}
		if cfg.Default != "one" {
			t.Errorf("default after migrate = %q, want one preserved", cfg.Default)
		}
		for alias, want := range map[string]string{"one": "pass-one-secret", "two": "pass-two-secret"} {
			if got := cfg.Servers[alias].Backend; got != config.BackendAES {
				t.Errorf("server %q backend = %q, want aes", alias, got)
			}
			if cfg.Servers[alias].ID == "" {
				t.Errorf("server %q has no persistent id after migrate", alias)
			}
			if got := h.resolveServerFor(alias).Password; got != want {
				t.Errorf("server %q password after migrate = %q, want preserved", alias, got)
			}
		}
		if h.keyring.calls() != 0 {
			t.Errorf("migrate to aes touched the keyring: %d calls", h.keyring.calls())
		}
	})

	t.Run("single_alias", func(t *testing.T) {
		h := newHarness(t)
		h.writeConfig(twoServerConfig)

		code := h.run("config", "migrate", "one", "--config", h.configPath, "--credential-backend", "aes")
		h.requireExit(code, 0)
		requireContains(t, "stdout", h.out(), "Server 'one' migrated")
		requireContains(t, "stdout", h.out(), "Credential backend: aes")
		requireNotContains(t, "combined", h.combined(), "pass-one-secret")
		requireNotContains(t, "combined", h.combined(), "pass-two-secret")
		cfg := h.loadConfig()
		if cfg.Version != "2.0" {
			t.Errorf("version after alias migrate = %q, want 2.0", cfg.Version)
		}
		if cfg.Default != "one" {
			t.Errorf("default after alias migrate = %q, want one", cfg.Default)
		}
		if got := h.resolveServerFor("one").Password; got != "pass-one-secret" {
			t.Errorf("one password = %q, want preserved", got)
		}
		if got := h.resolveServerFor("two").Password; got != "pass-two-secret" {
			t.Errorf("two password = %q, want preserved", got)
		}
		requireContains(t, "config file", h.readConfig(), "enc:v1:")
	})

	t.Run("errors", func(t *testing.T) {
		t.Run("unknown_alias", func(t *testing.T) {
			h := newHarness(t)
			h.writeConfig(twoServerConfig)
			before := h.readConfig()
			code := h.run("config", "migrate", "nosuch", "--config", h.configPath, "--credential-backend", "aes")
			h.requireExit(code, 1)
			if h.out() != "" {
				t.Errorf("failed migrate wrote to stdout: %q", h.out())
			}
			requireContains(t, "stderr", h.errOut(), "Error:")
			requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
			if got := h.readConfig(); got != before {
				t.Error("failed migrate modified the config file")
			}
		})
		t.Run("invalid_backend", func(t *testing.T) {
			h := newHarness(t)
			h.writeConfig(twoServerConfig)
			before := h.readConfig()
			code := h.run("config", "migrate", "--config", h.configPath, "--credential-backend", "bogus")
			h.requireExit(code, 2)
			requireContains(t, "stderr", h.errOut(), "invalid credential backend")
			if got := h.readConfig(); got != before {
				t.Error("invalid migrate backend modified the config file")
			}
			if h.keyring.calls() != 0 {
				t.Error("invalid migrate backend touched the keyring")
			}
		})
		t.Run("too_many_aliases", func(t *testing.T) {
			h := newHarness(t)
			h.writeConfig(twoServerConfig)
			code := h.run("config", "migrate", "one", "two", "--config", h.configPath)
			h.requireExit(code, 2)
			requireContains(t, "stderr", h.errOut(), "at most one server alias")
		})
	})
}

func TestHelpAndUsage(t *testing.T) {
	t.Run("root_help", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("--help")
		h.requireExit(code, 0)
		for _, want := range []string{
			"config", "ls", "exec", "login", "sftp", "ssh-pipe", "mcp",
			"--version", "Usage:", "config add",
		} {
			requireContains(t, "help", h.out(), want)
		}
		requireNotContains(t, "help", h.out(), "--config")
		if h.errOut() != "" {
			t.Errorf("help wrote to stderr: %q", h.errOut())
		}
	})

	t.Run("no_args_shows_help", func(t *testing.T) {
		h := newHarness(t)
		code := h.run()
		h.requireExit(code, 0)
		requireContains(t, "help", h.out(), "Usage:")
	})

	t.Run("exec_help", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("exec", "--help")
		h.requireExit(code, 0)
		for _, want := range []string{"<target>", "backend", "timeout", "account", "protocol", "Usage:"} {
			requireContains(t, "exec help", h.out(), want)
		}
		requireNotContains(t, "exec help", h.out(), "--config")
	})

	t.Run("login_help", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("login", "--help")
		h.requireExit(code, 0)
		for _, want := range []string{"<target>", "backend", "account", "protocol", "Ctrl+]", "auto", "websocket", "Usage:"} {
			requireContains(t, "login help", h.out(), want)
		}
		requireNotContains(t, "login help", h.out(), "--config")
		if h.errOut() != "" {
			t.Errorf("login help wrote to stderr: %q", h.errOut())
		}
	})

	t.Run("exec_help_documents_ws_merged_streams", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("exec", "--help")
		h.requireExit(code, 0)
		for _, want := range []string{"ws", "WebSocket", "merges remote stdout", "stderr"} {
			requireContains(t, "exec help", h.out(), want)
		}
	})

	t.Run("sftp_help", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("sftp", "--help")
		h.requireExit(code, 0)
		for _, want := range []string{
			"<src> <dst>", "parallel", "policy", "split-policy", "chroot",
			"no-verify", "recursive", "skip-hidden", "account", "Usage:",
			"Remote-to-remote relay", "streams the data directly",
		} {
			requireContains(t, "sftp help", h.out(), want)
		}
		// The live QA relay test skips only when help claims relay is
		// unavailable; relay is supported now, so no such wording may remain.
		low := strings.ToLower(h.out())
		for _, forbidden := range []string{"not implemented", "not supported", "unsupported", "not yet"} {
			requireNotContains(t, "sftp help", low, forbidden)
		}
		requireNotContains(t, "sftp help", h.out(), "--config")
		if h.errOut() != "" {
			t.Errorf("sftp help wrote to stderr: %q", h.errOut())
		}
		if h.loginCalls != 0 {
			t.Error("sftp --help contacted the server")
		}
	})

	t.Run("ssh_pipe_help", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("ssh-pipe", "--help")
		h.requireExit(code, 0)
		for _, want := range []string{"classic rsync", "openrsync", "-l <asset>", "<asset>[@<server>]"} {
			requireContains(t, "ssh-pipe help", h.out(), want)
		}
		if h.errOut() != "" {
			t.Errorf("ssh-pipe help wrote to stderr: %q", h.errOut())
		}
		if h.loginCalls != 0 {
			t.Error("ssh-pipe --help contacted the server")
		}
	})

	t.Run("config_help_lists_subcommands", func(t *testing.T) {
		h := newHarness(t)
		for _, args := range [][]string{{"config", "--help"}, {"config"}} {
			code := h.run(args...)
			h.requireExit(code, 0)
			for _, want := range []string{"add", "list", "remove", "set-default", "migrate"} {
				requireContains(t, "config help", h.out(), want)
			}
			requireNotContains(t, "config help", h.out(), "--config")
		}
	})

	t.Run("config_add_help", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("config", "add", "--help")
		h.requireExit(code, 0)
		for _, want := range []string{"credential-backend", "set-default", "OTP"} {
			requireContains(t, "config add help", h.out(), want)
		}
		requireNotContains(t, "config add help", h.out(), "--config")
	})

	t.Run("unknown_command", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("frobnicate")
		h.requireExit(code, 2)
		if h.out() != "" {
			t.Errorf("unknown command wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "unknown command")
		requireContains(t, "stderr", h.errOut(), "frobnicate")
	})

	t.Run("unknown_root_flag", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("--nope")
		h.requireExit(code, 2)
		if h.out() != "" {
			t.Errorf("unknown flag wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "unknown flag")
	})

	t.Run("unknown_config_subcommand", func(t *testing.T) {
		h := newHarness(t)
		code := h.run("config", "frobnicate")
		h.requireExit(code, 2)
		if h.out() != "" {
			t.Errorf("unknown config subcommand wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "unknown config subcommand")
	})
}

func TestLogLevels(t *testing.T) {
	t.Run("invalid_level_is_usage_error", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("-l", "verbose", "ls", "--config", h.configPath)
		h.requireExit(code, 2)
		if h.out() != "" {
			t.Errorf("invalid log level wrote to stdout: %q", h.out())
		}
		requireContains(t, "stderr", h.errOut(), "invalid log level")
		if h.loginCalls != 0 {
			t.Error("invalid log level triggered a login attempt")
		}
	})

	t.Run("debug_is_case_insensitive_and_goes_to_stderr", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.assets = testAssets()
		code := h.run("-l", "DEBUG", "ls", "--config", h.configPath)
		h.requireExit(code, 0)
		requireContains(t, "stderr", h.errOut(), "level=DEBUG")
		requireNotContains(t, "stdout", h.out(), "level=")
		requireNotContains(t, "stderr", h.errOut(), "secret-password-value")
		requireContains(t, "stdout", h.out(), "web-01")
	})

	t.Run("log_level_after_subcommand", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("ls", "--config", h.configPath, "-l", "debug")
		h.requireExit(code, 0)
		requireContains(t, "stderr", h.errOut(), "level=DEBUG")
	})

	t.Run("error_level_silences_info_logs", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("--log-level", "error", "ls", "--config", h.configPath)
		h.requireExit(code, 0)
		if h.errOut() != "" {
			t.Errorf("-l error still wrote to stderr: %q", h.errOut())
		}
		if h.out() != "No assets found.\n" {
			t.Errorf("stdout = %q, want %q", h.out(), "No assets found.\n")
		}
	})

	t.Run("warning_level_silences_info_logs", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		code := h.run("-l", "warning", "ls", "--config", h.configPath)
		h.requireExit(code, 0)
		if h.errOut() != "" {
			t.Errorf("-l warning wrote info logs to stderr: %q", h.errOut())
		}
	})

	t.Run("debug_error_does_not_print_password", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.loginErr = &jumpserver.AuthError{Op: "API login", Message: "API login failed: bad credentials"}
		code := h.run("-l", "debug", "ls", "--config", h.configPath)
		h.requireExit(code, 1)
		requireNotContains(t, "combined", h.combined(), "secret-password-value")
	})
}

func TestConfigPathDefaultResolution(t *testing.T) {
	// --config is absent: the store must resolve the platform default path
	// (HOME/XDG in the test environment), not a hard-coded location. The
	// config package's DefaultPath is exercised through the CLI error message,
	// which names the chosen path without creating anything.
	h := newHarness(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home+"/xdg-config")
	// A login must not happen; there is no config under the fake HOME.
	code := h.run("config", "list")
	h.requireExit(code, 1)
	if h.out() != "" {
		t.Errorf("missing default config wrote to stdout: %q", h.out())
	}
	requireContains(t, "stderr", strings.ToLower(h.errOut()), "not found")
	wantSuffix := "xdg-config/jms/config.yaml"
	requireContains(t, "stderr", h.errOut(), wantSuffix)
	if h.loginCalls != 0 {
		t.Error("missing default config triggered a login attempt")
	}
}

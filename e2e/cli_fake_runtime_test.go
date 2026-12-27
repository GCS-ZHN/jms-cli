package e2e

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// writeV1EncryptedConfig writes a v1 config whose password/otp are enc:v1
// values produced by the harness's independent AES implementation, exercising
// Python-compatible decryption at the CLI level.
func writeV1EncryptedConfig(t *testing.T, path, alias, host, username, password, otp string) {
	t.Helper()
	body := fmt.Sprintf(`version: 1.0
default: %s
servers:
  %s:
    host: %s
    username: %s
    password: %q
    otp_secret: %q
`, alias, alias, host, username,
		encryptV1(t, password, host, username),
		encryptV1(t, otp, host, username))
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write v1 encrypted config: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod v1 encrypted config: %v", err)
	}
}

func TestFakeLS(t *testing.T) {
	e, f := setupFake(t, fakeOptions{})
	f.writeV1ConfigFor(t, e.configPath, "fake", "")
	before := readFileString(t, e.configPath)
	beforeMode := fileMode(t, e.configPath)

	t.Run("list_all", func(t *testing.T) {
		res := e.run("ls", "--config", e.configPath)
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("ls", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "ls", res.combined())
		for _, want := range []string{"web-01", "db-01", "home_server", "10.0.0.11", "10.0.0.12", "10.0.0.14"} {
			if !strings.Contains(res.stdout, want) {
				t.Errorf("ls stdout missing %q:\n%s", want, res.stdout)
			}
		}
		if got := readFileString(t, e.configPath); got != before {
			t.Errorf("ls mutated the config file")
		}
		if got := fileMode(t, e.configPath); got != 0o600 || got != beforeMode {
			t.Errorf("config mode after ls = %o, want 0600 unchanged", got)
		}
	})

	t.Run("limit", func(t *testing.T) {
		res := e.run("ls", "--config", e.configPath, "-n", "2")
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("ls -n", res.stdout, res.stderr)
		for _, want := range []string{"web-01", "db-01"} {
			if !strings.Contains(res.stdout, want) {
				t.Errorf("ls -n 2 stdout missing %q:\n%s", want, res.stdout)
			}
		}
		for _, unwanted := range []string{"home_server", "10.0.0.13", "10.0.0.14"} {
			if strings.Contains(res.stdout, unwanted) {
				t.Errorf("ls -n 2 listed an asset beyond the limit (%q):\n%s", unwanted, res.stdout)
			}
		}
	})

	t.Run("search", func(t *testing.T) {
		res := e.run("ls", "--config", e.configPath, "-q", "web")
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("ls -q", res.stdout, res.stderr)
		for _, want := range []string{"web-01", "web", "10.0.0.11", "10.0.0.13"} {
			if !strings.Contains(res.stdout, want) {
				t.Errorf("ls -q web stdout missing %q:\n%s", want, res.stdout)
			}
		}
		for _, unwanted := range []string{"db-01", "10.0.0.12", "home_server", "10.0.0.14"} {
			if strings.Contains(res.stdout, unwanted) {
				t.Errorf("ls -q web stdout unexpectedly contains %q:\n%s", unwanted, res.stdout)
			}
		}
		if q := f.lastListQuery(); !strings.Contains(q, "search=web") {
			t.Errorf("ls -q request query = %q, want search=web", q)
		}
	})

	t.Run("server_arg_with_at", func(t *testing.T) {
		res := e.run("ls", "--config", e.configPath, "@fake", "-q", "db-01")
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("ls @fake", res.stdout, res.stderr)
		if !strings.Contains(res.stdout, "db-01") {
			t.Errorf("ls @fake -q db-01 missing db-01:\n%s", res.stdout)
		}
		if strings.Contains(res.stdout, "home_server") {
			t.Errorf("ls @fake -q db-01 returned unrelated asset:\n%s", res.stdout)
		}
	})

	t.Run("server_arg_plain", func(t *testing.T) {
		res := e.run("ls", "--config", e.configPath, "fake")
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("ls fake", res.stdout, res.stderr)
		if !strings.Contains(res.stdout, "web-01") {
			t.Errorf("ls fake missing web-01:\n%s", res.stdout)
		}
	})

	t.Run("unknown_server", func(t *testing.T) {
		authBefore := f.authCallCount()
		res := e.run("ls", "--config", e.configPath, "nosuch")
		assertExit(t, res, 1, e.secrets)
		if res.stdout != "" {
			t.Errorf("ls with unknown server wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "not found") && !strings.Contains(low, "unknown") && !strings.Contains(low, "available") {
			t.Errorf("unknown-server error not explanatory: %q", res.stderr)
		}
		if strings.Contains(res.stderr, "panic:") || strings.Contains(res.stderr, "goroutine ") {
			t.Errorf("unknown-server error crashed:\n%s", res.stderr)
		}
		if f.authCallCount() != authBefore {
			t.Errorf("unknown server triggered a login attempt")
		}
	})

	f.assertClean(t)
}

func TestFakeAuthPaths(t *testing.T) {
	t.Run("wrong_password", func(t *testing.T) {
		e, f := setupFake(t, fakeOptions{})
		wrong := "Wrong-Pass-" + randomHex(6)
		writeV1Config(t, e.configPath, "fake", v1Server{
			alias: "fake", host: f.URL(), username: f.username, password: wrong,
		})
		e.secrets = append(e.secrets, wrong)
		before := readFileString(t, e.configPath)

		res := e.run("ls", "--config", e.configPath)
		assertExit(t, res, 1, e.secrets)
		e.assertNoSecrets("wrong password", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "wrong password", res.combined())
		if strings.TrimSpace(res.stdout) != "" {
			t.Errorf("failed login wrote to stdout: %q", res.stdout)
		}
		if strings.TrimSpace(res.stderr) == "" {
			t.Errorf("failed login produced no error on stderr")
		}
		if strings.Contains(res.stderr, "panic:") || strings.Contains(res.stderr, "goroutine ") {
			t.Errorf("failed login crashed:\n%s", res.stderr)
		}
		if readFileString(t, e.configPath) != before {
			t.Errorf("failed login mutated the config file")
		}
		if f.authCallCount() == 0 {
			t.Errorf("wrong-password test never reached the fake auth endpoint")
		}
	})

	t.Run("form_cookie_missing", func(t *testing.T) {
		e, f := setupFake(t, fakeOptions{omitSessionCookie: true})
		f.writeV1ConfigFor(t, e.configPath, "fake", "")
		before := readFileString(t, e.configPath)

		res := e.run("ls", "--config", e.configPath)
		assertExit(t, res, 1, e.secrets)
		e.assertNoSecrets("form cookie missing", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "form cookie missing", res.combined())
		if res.stdout != "" {
			t.Errorf("missing form cookie wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "session") && !strings.Contains(low, "cookie") && !strings.Contains(low, "form") && !strings.Contains(low, "login") {
			t.Errorf("missing form cookie error not explanatory: %q", res.stderr)
		}
		if readFileString(t, e.configPath) != before {
			t.Errorf("failed form login mutated the config file")
		}
	})

	t.Run("bearer_rejected", func(t *testing.T) {
		e, f := setupFake(t, fakeOptions{expireBearer: true})
		f.writeV1ConfigFor(t, e.configPath, "fake", "")

		res := e.run("ls", "--config", e.configPath)
		assertExit(t, res, 1, e.secrets)
		e.assertNoSecrets("bearer rejected", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "bearer rejected", res.combined())
		if strings.TrimSpace(res.stdout) != "" {
			t.Errorf("API 401 wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "401") && !strings.Contains(low, "unauthorized") && !strings.Contains(low, "auth") {
			t.Errorf("API 401 error not classified: %q", res.stderr)
		}
	})

	t.Run("v1_aes_roundtrip", func(t *testing.T) {
		e, f := setupFake(t, fakeOptions{})
		otp := fakeOTPSecret
		writeV1EncryptedConfig(t, e.configPath, "fake", f.URL(), f.username, f.password, otp)
		e.syncFakeSecrets(f)
		cfg := parseConfigFile(t, e.configPath)
		e.secrets = append(e.secrets, otp, cfg.Servers["fake"].Password, cfg.Servers["fake"].OTPSecret)

		res := e.run("ls", "--config", e.configPath)
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("v1 aes roundtrip", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "v1 aes roundtrip", res.combined())
		if !strings.Contains(res.stdout, "web-01") {
			t.Errorf("ls with encrypted v1 config missing assets:\n%s", res.stdout)
		}
	})

	t.Run("decrypt_failure", func(t *testing.T) {
		e, f := setupFake(t, fakeOptions{})
		body := fmt.Sprintf(`version: 1.0
default: fake
servers:
  fake:
    host: %s
    username: alice
    password: "enc:v1:AAAA"
    otp_secret: ""
`, f.URL())
		if err := os.WriteFile(e.configPath, []byte(body), 0o600); err != nil {
			t.Fatalf("write bad-cipher config: %v", err)
		}
		authBefore := f.authCallCount()

		res := e.run("ls", "--config", e.configPath)
		assertExit(t, res, 1, e.secrets)
		if res.stdout != "" {
			t.Errorf("decrypt failure wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "decrypt") && !strings.Contains(low, "credential") && !strings.Contains(low, "password") && !strings.Contains(low, "decode") {
			t.Errorf("decrypt failure error not explanatory: %q", res.stderr)
		}
		if strings.Contains(res.stderr, "panic:") || strings.Contains(res.stderr, "goroutine ") {
			t.Errorf("decrypt failure crashed:\n%s", res.stderr)
		}
		if f.authCallCount() != authBefore {
			t.Errorf("decrypt failure still contacted the server")
		}
	})

	t.Run("mfa_no_secret", func(t *testing.T) {
		e, f := setupFake(t, fakeOptions{requireMFA: true})
		f.writeV1ConfigFor(t, e.configPath, "fake", "")

		res := e.run("ls", "--config", e.configPath)
		assertExit(t, res, 1, e.secrets)
		e.assertNoSecrets("mfa without secret", res.stdout, res.stderr)
		if strings.TrimSpace(res.stdout) != "" {
			t.Errorf("MFA failure wrote to stdout: %q", res.stdout)
		}
		if strings.Contains(res.stderr, "panic:") || strings.Contains(res.stderr, "goroutine ") {
			t.Errorf("MFA failure crashed:\n%s", res.stderr)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "mfa") && !strings.Contains(low, "otp") && !strings.Contains(low, "verification") && !strings.Contains(low, "code") {
			t.Errorf("MFA-required error not explanatory: %q", res.stderr)
		}
		if codes := f.challengeSnapshot(); len(codes) != 0 {
			t.Errorf("MFA challenge was called without a code: %v", codes)
		}
	})

	for _, field := range []string{"code", "error", "both"} {
		t.Run("mfa_"+field, func(t *testing.T) {
			e, f := setupFake(t, fakeOptions{requireMFA: true, mfaField: field})
			otp := fakeOTPSecret
			f.writeV1ConfigFor(t, e.configPath, "fake", otp)

			res := e.run("ls", "--config", e.configPath)
			e.syncFakeSecrets(f)
			e.secrets = append(e.secrets, otp)
			e.secrets = append(e.secrets, f.challengeSnapshot()...)
			assertExit(t, res, 0, e.secrets)
			e.assertNoSecrets("mfa "+field, res.stdout, res.stderr)
			assertNoCredentialPatterns(t, "mfa "+field, res.combined())
			if !strings.Contains(res.stdout, "web-01") {
				t.Errorf("MFA login succeeded but ls missing assets:\n%s", res.stdout)
			}
			codes := f.challengeSnapshot()
			if len(codes) == 0 {
				t.Fatalf("server asked for MFA but no challenge request was sent")
			}
			for _, code := range codes {
				if !validTOTP(otp, code) {
					t.Errorf("challenge code %q is not a valid TOTP for the configured secret", code)
				}
			}
		})
	}

	t.Run("debug_logs_no_secret", func(t *testing.T) {
		e, f := setupFake(t, fakeOptions{})
		f.writeV1ConfigFor(t, e.configPath, "fake", "")

		res := e.run("-l", "debug", "ls", "--config", e.configPath)
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("debug ls", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "debug ls", res.combined())

		// Debug mode on a failing auth must still not print the password.
		e2 := newTestEnv(t)
		wrong := "Wrong-Debug-Pass-" + randomHex(6)
		writeV1Config(t, e2.configPath, "fake", v1Server{
			alias: "fake", host: f.URL(), username: f.username, password: wrong,
		})
		e2.secrets = append(e2.secrets, f.liveSecrets()...)
		e2.secrets = append(e2.secrets, wrong)
		res2 := e2.run("-l", "debug", "ls", "--config", e2.configPath)
		assertExit(t, res2, 1, e2.secrets)
		e2.assertNoSecrets("debug wrong password", res2.stdout, res2.stderr)
	})
}

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests exercise the CLI's config commands against testdata fixtures and
// local temp files only. They never contact a JumpServer or the user's real
// config/keyring. They are local evidence, not live-server acceptance.

func lineContaining(out, needle string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}

func TestFakeConfigListFixtures(t *testing.T) {
	cases := []struct {
		name        string
		fixture     string
		alias       string
		host        string
		username    string
		defaultSeen bool
		secrets     func(t *testing.T, raw string) []string
	}{
		{
			name: "v1_plaintext", fixture: "v1_plaintext_config.yaml",
			alias: "legacy-plain", host: "legacy-plain.invalid", username: "alice", defaultSeen: true,
			secrets: func(t *testing.T, raw string) []string {
				return []string{"fixture-plain-password-not-real"}
			},
		},
		{
			name: "v1_encrypted", fixture: "v1_encrypted_config.yaml",
			alias: "legacy-enc", host: "legacy-enc.invalid", username: "bob", defaultSeen: true,
			secrets: func(t *testing.T, raw string) []string {
				return []string{
					"fixture-enc-password-not-real", "JBSWY3DPEHPK3PXP",
					encryptedValueFor(t, raw, "legacy-enc"),
				}
			},
		},
		{
			name: "v2_aes", fixture: "v2_aes_config.yaml",
			alias: "v2-aes", host: "v2-aes.invalid", username: "carol", defaultSeen: true,
			secrets: func(t *testing.T, raw string) []string {
				return []string{
					"fixture-v2-aes-password-not-real", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ",
					encryptedValueFor(t, raw, "v2-aes"),
				}
			},
		},
		{
			name: "v2_keyring_metadata_only", fixture: "v2_keyring_config.yaml",
			alias: "v2-keyring", host: "v2-keyring.invalid", username: "dave", defaultSeen: true,
			secrets: func(t *testing.T, raw string) []string { return nil },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			copyFixture(t, tc.fixture, e.configPath)
			before := readFileString(t, e.configPath)
			beforeMode := fileMode(t, e.configPath)
			e.secrets = append(e.secrets, tc.secrets(t, before)...)

			res := e.run("config", "list", "--config", e.configPath)
			assertExit(t, res, 0, e.secrets)
			e.assertNoSecrets("config list "+tc.name, res.stdout, res.stderr)
			assertNoCredentialPatterns(t, "config list "+tc.name, res.combined())

			for _, want := range []string{tc.alias, tc.host, tc.username} {
				if !strings.Contains(res.stdout, want) {
					t.Errorf("config list stdout missing %q:\n%s", want, res.stdout)
				}
			}
			if tc.defaultSeen {
				line := lineContaining(res.stdout, tc.alias)
				if !strings.Contains(line, "*") {
					t.Errorf("config list did not mark %q as default on its line: %q", tc.alias, line)
				}
			}

			// Listing is metadata-only: it must not rewrite the file.
			after := readFileString(t, e.configPath)
			if after != before {
				t.Errorf("config list mutated the config file")
			}
			if got := fileMode(t, e.configPath); got != beforeMode || got != 0o600 {
				t.Errorf("config file mode after list = %o, want 0600 (unchanged)", got)
			}
		})
	}
}

// encryptedValueFor returns the first enc:v1 ciphertext stored for alias, so
// tests can assert ciphertext itself never reaches stdout/stderr.
func encryptedValueFor(t *testing.T, raw, alias string) string {
	t.Helper()
	cfg := parseConfigText(t, raw)
	srv, ok := cfg.Servers[alias]
	if !ok {
		t.Fatalf("fixture has no server %q", alias)
	}
	if srv.Password != "" {
		return srv.Password
	}
	return srv.OTPSecret
}

func TestFakeConfigListMissingAndMalformed(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		e := newTestEnv(t)
		res := e.run("config", "list", "--config", e.configPath)
		assertExit(t, res, 1, nil)
		if strings.TrimSpace(res.stdout) != "" {
			t.Errorf("config list on missing file wrote to stdout: %q", res.stdout)
		}
		low := strings.ToLower(res.stderr)
		if !strings.Contains(low, "not found") && !strings.Contains(low, "no such file") && !strings.Contains(low, "config") {
			t.Errorf("config list missing-file error not explanatory: %q", res.stderr)
		}
		if strings.Contains(res.stderr, "goroutine ") || strings.Contains(res.stderr, "panic:") {
			t.Errorf("config list crashed instead of a clean error:\n%s", res.stderr)
		}
		if _, err := os.Stat(e.configPath); !os.IsNotExist(err) {
			t.Errorf("config list created the config file")
		}
	})

	t.Run("malformed", func(t *testing.T) {
		e := newTestEnv(t)
		bad := "version: 1.0\nservers: [this is: not valid yaml\n"
		if err := os.WriteFile(e.configPath, []byte(bad), 0o600); err != nil {
			t.Fatalf("write malformed config: %v", err)
		}
		res := e.run("config", "list", "--config", e.configPath)
		assertExit(t, res, 1, nil)
		if strings.Contains(res.stderr, "goroutine ") || strings.Contains(res.stderr, "panic:") {
			t.Errorf("malformed config crashed instead of a clean error:\n%s", res.stderr)
		}
		if res.stdout != "" {
			t.Errorf("malformed config wrote to stdout: %q", res.stdout)
		}
		if got := readFileString(t, e.configPath); got != bad {
			t.Errorf("malformed config file was overwritten")
		}
	})
}

// verifyServerSecret checks that a stored password/otp either is plaintext
// (legacy file) or decrypts with the independent Python-compatible KDF.
func verifyServerSecret(t *testing.T, cfg parsedConfig, alias, field, want string) {
	t.Helper()
	srv, ok := cfg.Servers[alias]
	if !ok {
		t.Fatalf("server %q missing from config", alias)
	}
	got := srv.Password
	if field == "otp" {
		got = srv.OTPSecret
	}
	if got == "" && want == "" {
		return
	}
	plain, err := decryptV1(t, got, srv.Host, srv.Username)
	if err != nil {
		t.Fatalf("server %q %s failed independent v1 decryption: %v (stored prefix enc:v1? %v)", alias, field, err, strings.HasPrefix(got, encPrefix))
	}
	if plain != want {
		t.Fatalf("server %q %s decrypted to %q, want %q", alias, field, plain, want)
	}
}

func TestFakeConfigSetDefaultRemove(t *testing.T) {
	e := newTestEnv(t)
	passOne := "canary-one-pass-" + randomHex(6)
	passTwo := "canary-two-pass-" + randomHex(6)
	writeV1Config(t, e.configPath, "one",
		v1Server{alias: "one", host: "one.invalid", username: "u1", password: passOne},
		v1Server{alias: "two", host: "two.invalid", username: "u2", password: passTwo},
	)
	e.secrets = append(e.secrets, passOne, passTwo)

	res := e.run("config", "set-default", "two", "--config", e.configPath)
	assertExit(t, res, 0, e.secrets)
	e.assertNoSecrets("config set-default", res.stdout, res.stderr)
	assertNoCredentialPatterns(t, "config set-default", res.combined())
	if got := fileMode(t, e.configPath); got != 0o600 {
		t.Errorf("config file mode after set-default = %o, want 0600", got)
	}
	cfg := parseConfigFile(t, e.configPath)
	if cfg.Default != "two" {
		t.Errorf("config default = %q, want two after set-default", cfg.Default)
	}
	verifyServerSecret(t, cfg, "one", "password", passOne)
	verifyServerSecret(t, cfg, "two", "password", passTwo)

	list := e.run("config", "list", "--config", e.configPath)
	assertExit(t, list, 0, e.secrets)
	e.assertNoSecrets("config list after set-default", list.stdout, list.stderr)
	if line := lineContaining(list.stdout, "two"); !strings.Contains(line, "*") {
		t.Errorf("default marker not on 'two' line after set-default: %q", line)
	}
	if line := lineContaining(list.stdout, "one"); strings.Contains(line, "*") {
		t.Errorf("default marker still on 'one' line after set-default: %q", line)
	}

	res = e.run("config", "remove", "one", "-y", "--config", e.configPath)
	assertExit(t, res, 0, e.secrets)
	e.assertNoSecrets("config remove", res.stdout, res.stderr)
	assertNoCredentialPatterns(t, "config remove", res.combined())
	if got := fileMode(t, e.configPath); got != 0o600 {
		t.Errorf("config file mode after remove = %o, want 0600", got)
	}
	cfg = parseConfigFile(t, e.configPath)
	if _, ok := cfg.Servers["one"]; ok {
		t.Errorf("server 'one' still present after remove")
	}
	if _, ok := cfg.Servers["two"]; !ok {
		t.Errorf("server 'two' disappeared after removing 'one'")
	}
	verifyServerSecret(t, cfg, "two", "password", passTwo)

	// Removing an unknown alias is a clean runtime error (exit 1), file intact.
	before := readFileString(t, e.configPath)
	bad := e.run("config", "remove", "nosuch", "-y", "--config", e.configPath)
	assertExit(t, bad, 1, e.secrets)
	if strings.Contains(bad.stderr, "panic:") || strings.Contains(bad.stderr, "goroutine ") {
		t.Errorf("remove unknown alias crashed:\n%s", bad.stderr)
	}
	if readFileString(t, e.configPath) != before {
		t.Errorf("failed remove modified the config file")
	}
}

func TestFakeConfigMigrateV1ToAES(t *testing.T) {
	t.Run("encrypted_v1_fixture", func(t *testing.T) {
		e := newTestEnv(t)
		copyFixture(t, "v1_encrypted_config.yaml", e.configPath)
		rawBefore := readFileString(t, e.configPath)
		cfgBefore := parseConfigText(t, rawBefore)
		e.secrets = append(e.secrets,
			"fixture-enc-password-not-real", "JBSWY3DPEHPK3PXP",
			cfgBefore.Servers["legacy-enc"].Password, cfgBefore.Servers["legacy-enc"].OTPSecret,
		)

		res := e.run("config", "migrate", "--config", e.configPath, "--credential-backend", "aes")
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("config migrate", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "config migrate", res.combined())

		rawAfter := readFileString(t, e.configPath)
		cfg := parseConfigText(t, rawAfter)
		if versionMajor(cfg.Version) != "2" {
			t.Errorf("config version after migrate = %v, want 2.x", cfg.Version)
		}
		srv, ok := cfg.Servers["legacy-enc"]
		if !ok {
			t.Fatalf("legacy-enc missing after migrate")
		}
		if srv.CredentialBackend != "aes" {
			t.Errorf("credential_backend = %q, want aes", srv.CredentialBackend)
		}
		if srv.ID == "" {
			t.Errorf("migrated server has no persistent opaque id")
		}
		if cfg.Default != "legacy-enc" {
			t.Errorf("default changed to %q during migrate", cfg.Default)
		}
		if strings.Contains(rawAfter, "fixture-enc-password-not-real") || strings.Contains(rawAfter, "JBSWY3DPEHPK3PXP") {
			t.Errorf("migrated config still contains plaintext credentials")
		}
		if !strings.HasPrefix(srv.Password, encPrefix) || !strings.HasPrefix(srv.OTPSecret, encPrefix) {
			t.Errorf("migrated credentials are not enc:v1 encrypted (password prefix ok=%v, otp prefix ok=%v)",
				strings.HasPrefix(srv.Password, encPrefix), strings.HasPrefix(srv.OTPSecret, encPrefix))
		}
		verifyServerSecret(t, cfg, "legacy-enc", "password", "fixture-enc-password-not-real")
		verifyServerSecret(t, cfg, "legacy-enc", "otp", "JBSWY3DPEHPK3PXP")
		if got := fileMode(t, e.configPath); got != 0o600 {
			t.Errorf("config file mode after migrate = %o, want 0600", got)
		}

		list := e.run("config", "list", "--config", e.configPath)
		assertExit(t, list, 0, e.secrets)
		e.assertNoSecrets("config list after migrate", list.stdout, list.stderr)
	})

	t.Run("plaintext_v1_fixture", func(t *testing.T) {
		e := newTestEnv(t)
		copyFixture(t, "v1_plaintext_config.yaml", e.configPath)
		e.secrets = append(e.secrets, "fixture-plain-password-not-real")

		res := e.run("config", "migrate", "--config", e.configPath, "--credential-backend", "aes")
		assertExit(t, res, 0, e.secrets)
		e.assertNoSecrets("config migrate plaintext", res.stdout, res.stderr)
		assertNoCredentialPatterns(t, "config migrate plaintext", res.combined())

		rawAfter := readFileString(t, e.configPath)
		if strings.Contains(rawAfter, "fixture-plain-password-not-real") {
			t.Errorf("migrated config still contains the plaintext password")
		}
		cfg := parseConfigText(t, rawAfter)
		if versionMajor(cfg.Version) != "2" {
			t.Errorf("config version after migrate = %v, want 2.x", cfg.Version)
		}
		srv := cfg.Servers["legacy-plain"]
		if srv.CredentialBackend != "aes" {
			t.Errorf("credential_backend = %q, want aes", srv.CredentialBackend)
		}
		if !strings.HasPrefix(srv.Password, encPrefix) {
			t.Errorf("migrated plaintext password is not enc:v1 encrypted")
		}
		verifyServerSecret(t, cfg, "legacy-plain", "password", "fixture-plain-password-not-real")
		if got := fileMode(t, e.configPath); got != 0o600 {
			t.Errorf("config file mode after migrate = %o, want 0600", got)
		}
	})
}

// TestFakeConfigAddInteractiveAES drives `jms config add` through a real PTY
// against the fake JumpServer: host/username/password/confirm/OTP prompts,
// credential validation before saving, v2 AES storage, 0600, default marker,
// and no secret/ciphertext in terminal output.
func TestFakeConfigAddInteractiveAES(t *testing.T) {
	e, f := setupFake(t, fakeOptions{})
	requireBuilt(t)
	// Point --config at a not-yet-existing nested path so the test also checks
	// that the CLI creates the config directory 0700 and the file 0600.
	e.configPath = filepath.Join(e.dir, "newconfig", "nested", "config.yaml")

	steps := configAddSteps(liveCreds{
		host:     f.URL(),
		username: f.username,
		password: f.password,
		otp:      "",
	})
	res := runInteractiveCLI(t, e.dir, e.env, jmsBin,
		[]string{"config", "add", "fake", "--config", e.configPath, "--credential-backend", "aes", "--set-default"},
		steps, e.secrets, 30*time.Second)
	e.assertNoSecrets("fake config add", res.output)
	assertNoCredentialPatterns(t, "fake config add", res.output)
	if res.exitCode != 0 {
		t.Fatalf("config add exited %d; output (redacted):\n%s", res.exitCode, redact(res.output, e.secrets))
	}

	raw := readFileString(t, e.configPath)
	cfg := parseConfigText(t, raw)
	if versionMajor(cfg.Version) != "2" {
		t.Errorf("config add version = %v, want 2.x", cfg.Version)
	}
	srv, ok := cfg.Servers["fake"]
	if !ok {
		t.Fatalf("config add did not save alias 'fake'")
	}
	if srv.CredentialBackend != "aes" {
		t.Errorf("credential_backend = %q, want aes", srv.CredentialBackend)
	}
	if srv.Host != f.URL() || srv.Username != f.username {
		t.Errorf("saved host/username = %q/%q, want fake server values", srv.Host, srv.Username)
	}
	if srv.ID == "" {
		t.Errorf("saved server has no persistent opaque id")
	}
	if cfg.Default != "fake" {
		t.Errorf("default = %q, want fake (--set-default)", cfg.Default)
	}
	if strings.Contains(raw, f.password) {
		t.Errorf("config add wrote the plaintext password to config.yaml")
	}
	if !strings.HasPrefix(srv.Password, encPrefix) {
		t.Errorf("saved password is not enc:v1 encrypted")
	}
	if got, err := decryptV1(t, srv.Password, srv.Host, srv.Username); err != nil || got != f.password {
		t.Errorf("saved password failed independent v1 decryption (err=%v, match=%v)", err, got == f.password)
	}
	if srv.OTPSecret != "" {
		t.Errorf("empty OTP prompt produced a non-empty otp_secret field")
	}
	if got := fileMode(t, e.configPath); got != 0o600 {
		t.Errorf("config after add mode = %o, want 0600", got)
	}
	if got := fileMode(t, filepath.Dir(e.configPath)); got != 0o700 {
		t.Errorf("config directory created by CLI mode = %o, want 0700", got)
	}
	e.secrets = append(e.secrets, srv.Password, srv.OTPSecret)

	list := e.run("config", "list", "--config", e.configPath)
	assertExit(t, list, 0, e.secrets)
	e.assertNoSecrets("config list after add", list.stdout, list.stderr)
	assertNoCredentialPatterns(t, "config list after add", list.combined())
	if !strings.Contains(list.stdout, "fake") || !strings.Contains(list.stdout, f.URL()) || !strings.Contains(list.stdout, f.username) {
		t.Errorf("config list after add missing server metadata:\n%s", list.stdout)
	}
	if line := lineContaining(list.stdout, "fake"); !strings.Contains(line, "*") {
		t.Errorf("config list after add does not mark 'fake' as default: %q", line)
	}

	ls := e.run("ls", "--config", e.configPath)
	e.syncFakeSecrets(f)
	e.assertNoSecrets("ls after add", ls.stdout, ls.stderr)
	assertNoCredentialPatterns(t, "ls after add", ls.combined())
	assertExit(t, ls, 0, e.secrets)
	if !strings.Contains(ls.stdout, "web-01") {
		t.Errorf("ls using the config saved by config add did not list assets:\n%s", ls.stdout)
	}
	f.assertClean(t)
}

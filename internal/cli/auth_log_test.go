package cli

import (
	"testing"

	"github.com/GCS-ZHN/jms-cli/internal/jumpserver"
)

func TestAuthInfoLoggingOnlyForRealAuthentication(t *testing.T) {
	t.Run("cache hit is silent", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.assets = testAssets()
		if code := h.run("ls", "--config", h.configPath); code != ExitOK {
			t.Fatalf("exit = %d, stderr=%q", code, h.errOut())
		}
		requireNotContains(t, "stderr", h.errOut(), "Authenticating to JumpServer")
		requireNotContains(t, "stderr", h.errOut(), "Reauthenticating JumpServer session")
	})

	t.Run("initial authentication is visible", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.assets = testAssets()
		h.authEvent = &jumpserver.AuthEvent{
			Kind: jumpserver.AuthEventLogin, APILogin: true, WebLogin: true,
		}
		if code := h.run("ls", "--config", h.configPath); code != ExitOK {
			t.Fatalf("exit = %d, stderr=%q", code, h.errOut())
		}
		for _, want := range []string{
			"Authenticating to JumpServer", "api_login=true", "web_login=true",
		} {
			requireContains(t, "stderr", h.errOut(), want)
		}
		requireNotContains(t, "stderr", h.errOut(), "Reauthenticating JumpServer session")
	})

	t.Run("recovery is visible with its reason", func(t *testing.T) {
		h := newHarness(t)
		h.writeDefaultConfig()
		h.session.assets = testAssets()
		h.authEvent = &jumpserver.AuthEvent{
			Kind: jumpserver.AuthEventRefresh, APILogin: true, WebLogin: true,
			Reason: "websocket_cookie",
		}
		if code := h.run("ls", "--config", h.configPath); code != ExitOK {
			t.Fatalf("exit = %d, stderr=%q", code, h.errOut())
		}
		for _, want := range []string{
			"Reauthenticating JumpServer session", "reason=websocket_cookie",
			"api_login=true", "web_login=true",
		} {
			requireContains(t, "stderr", h.errOut(), want)
		}
	})
}

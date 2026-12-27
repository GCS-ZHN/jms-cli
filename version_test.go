package jms_test

import (
	"os"
	"testing"

	"github.com/GCS-ZHN/jms-cli"
)

// TestVersionDefault checks the source-build default. It is skipped when the
// build-injected version test run sets JMS_EXPECT_VERSION.
func TestVersionDefault(t *testing.T) {
	if os.Getenv("JMS_EXPECT_VERSION") != "" {
		t.Skip("build-injected version run")
	}
	if jms.Version != "dev" {
		t.Fatalf("default jms.Version = %q, want %q", jms.Version, "dev")
	}
}

// TestVersionBuild supports verifying release injection:
//
//	JMS_EXPECT_VERSION=v9.9.9 go test -ldflags "-X github.com/GCS-ZHN/jms-cli.Version=v9.9.9" -run TestVersion .
func TestVersionBuild(t *testing.T) {
	want := os.Getenv("JMS_EXPECT_VERSION")
	if want == "" {
		want = "dev"
	}
	if jms.Version != want {
		t.Fatalf("jms.Version = %q, want %q (set JMS_EXPECT_VERSION and build with -ldflags -X github.com/GCS-ZHN/jms-cli.Version=...)", jms.Version, want)
	}
}

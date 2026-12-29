package rpc

import "github.com/GCS-ZHN/jms-cli/internal/buildinfo"

// testToken is a valid 64-character token used by tests. It is not a secret.
const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// testBuild is a verifiable build identity for tests.
var testBuild = buildinfo.Info{Version: "1.2.3", Revision: "abc123def456"}

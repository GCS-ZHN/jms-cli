// Command jms is the jms-cli entry point: an SSH-style client for JumpServer
// v4 bastion assets.
package main

import (
	"context"
	"os"

	"github.com/GCS-ZHN/jms-cli/internal/cli"
)

func main() {
	// All exit-code mapping lives in cli.Run so it can be tested without a
	// subprocess; main only supplies the process streams and exits.
	os.Exit(cli.Run(context.Background(), os.Args[1:], cli.DefaultDeps()))
}

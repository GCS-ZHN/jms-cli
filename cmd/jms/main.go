// Command jms is the jms-cli entry point: an SSH-style client for JumpServer
// v4 bastion assets.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/GCS-ZHN/jms-cli/internal/cli"
	"github.com/GCS-ZHN/jms-cli/internal/update"
)

func main() {
	if handled, err := update.RunHelperFromEnvironment(); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, "jms update helper:", err)
			os.Exit(1)
		}
		return
	}
	if err := update.WaitForPending(); err != nil {
		fmt.Fprintln(os.Stderr, "jms update:", err)
		os.Exit(1)
	}
	if message := update.TakeNotification(); message != "" {
		fmt.Fprintln(os.Stderr, message)
	}
	// All exit-code mapping lives in cli.Run so it can be tested without a
	// subprocess; main only supplies the process streams and exits.
	os.Exit(cli.Run(context.Background(), os.Args[1:], cli.DefaultDeps()))
}

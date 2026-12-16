// Keg - a comfortable human VCS CLI for MonoFS.
package main

import (
	"fmt"
	"os"

	"github.com/radryc/monofs/internal/kegcli"
)

var (
	// Version information (injected at build time).
	Version   = "dev"
	Commit    = "unknown"
	BuildTime = "unknown"
)

func main() {
	kegcli.Version = Version
	err := kegcli.Run(os.Args[1:], os.Stdout, os.Stderr)
	if err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "keg: %v\n", err)
	os.Exit(kegcli.ExitCode(err))
}

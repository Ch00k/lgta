// Command lgta reviews pull requests and merge requests with several AI agents.
package main

import (
	"os"

	"github.com/Ch00k/lgta/internal/cli"
)

// version is set by the Makefile and by releases. It is empty after a plain "go install".
var version string

func main() {
	os.Exit(cli.Main(version))
}

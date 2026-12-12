// Command pigeonhole is mail and a status board for parallel coding agents.
// Every invocation runs and exits: there is no server and no daemon.
package main

import (
	"os"

	"github.com/Baukebrenninkmeijer/pigeonhole/internal/cli"
)

func main() {
	os.Exit(cli.FromEnv().Main(os.Args[1:]))
}

// The command line program. The name of this folder is the name of the program.
package main

import (
	"os"

	"github.com/inevitable-lettus/auto-deploy/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr)) }

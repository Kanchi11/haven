// Command haven is the CLI people and coding agents use to deploy and share
// apps. M0 ships only "version"; "deploy" arrives in M1 and "share" in M2.
package main

import (
	"fmt"
	"os"

	"github.com/Kanchi11/haven/internal/version"
)

const usage = `haven deploys small apps and shares them with your team.

Usage:
  haven version     print the version
  haven deploy      deploy the app in this folder (coming in M1)
  haven share       share an app with someone (coming in M2)
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Print(usage)
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Println("haven", version.Version)
		return 0
	case "deploy", "share":
		fmt.Fprintf(os.Stderr, "haven %s is not built yet; see docs/design.md for the milestone plan\n", args[0])
		return 1
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

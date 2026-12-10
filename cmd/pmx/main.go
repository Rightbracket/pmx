// Command pmx gives humans and LLM agents gated access to Proton Mail through
// a locally running Proton Mail Bridge. See DESIGN.md.
package main

import (
	"fmt"
	"os"

	"github.com/Rightbracket/pmx/internal/commands"
)

func main() {
	env, err := commands.SystemEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "pmx:", err)
		os.Exit(1)
	}
	os.Exit(commands.Run(env))
}

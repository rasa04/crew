// Command crew built from the module's root, as go install
// github.com/rasa04/crew@latest builds it for devices that update that way;
// cmd/crew is the same command.
package main

import (
	"fmt"
	"log"
	"os"

	"github.com/rasa04/crew/internal/cli"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	if err := cli.Run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "crew:", err)
		os.Exit(1)
	}
}

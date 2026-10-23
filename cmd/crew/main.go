// Command crew is a chat where people, agents and loops work together;
// crew help says how to use it.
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

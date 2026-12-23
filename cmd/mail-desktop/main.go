// Command mail-desktop is the MailPrune desktop entry point.
package main

import (
	"fmt"
	"os"

	"github.com/learningdog1/mailprune/ui"
)

func main() {
	if err := ui.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "mailprune:", err)
		os.Exit(1)
	}
}

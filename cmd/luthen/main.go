package main

import (
	"fmt"
	"os"
)

const usage = `Luthen CLI — Erase the data. Keep the proof.

Usage:
  luthen <command> [flags]

Commands (implemented in later milestones):
  request   start a deletion request
  status    show a deletion request
  report    fetch a signed evidence report
  verify    verify a report offline
  backup    create or restore an encrypted demo backup
`

func main() {
	if len(os.Args) > 1 && os.Args[1] != "-h" && os.Args[1] != "--help" {
		fmt.Fprintf(os.Stderr, "luthen: command %q is not implemented yet\n\n%s", os.Args[1], usage)
		os.Exit(1)
	}
	fmt.Print(usage)
}

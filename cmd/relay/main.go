package main

import (
	"os"

	"relay/internal/cli"
)

func main() {
	os.Exit(cli.Runner{Args: os.Args[1:]}.Run())
}

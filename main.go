package main

import (
	"fmt"
	"os"

	"g5d.dev/drover/internal/drover"
)

func main() {
	if err := drover.Execute(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

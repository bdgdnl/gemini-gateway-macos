//go:build !windows && gatewaytester

package main

import "os"

func main() {
	if len(os.Args) <= 1 || !runTestCommand(os.Args[1:]) {
		os.Exit(2)
	}
}

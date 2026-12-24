// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// modbee-vpn is ModBee's remote access as a program of its own, run by another: each mode speaks JSON lines on stdin
// and stdout with the program that started it and ends with it.
package main

import (
	"fmt"
	"os"
)

func main() {
	mode := ""
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	var err error
	switch mode {
	case "site":
		err = runSite(os.Stdin, os.Stdout)
	default:
		fmt.Fprintln(os.Stderr, "usage: modbee-vpn site")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "modbee-vpn:", err)
		os.Exit(1)
	}
}

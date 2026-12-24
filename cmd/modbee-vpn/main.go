// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Command modbee-vpn is remote access to devices and their networks, for the programs that start it.
//
//	modbee-vpn site       a device's end: it opens a session only when it is asked
//	modbee-vpn client     sessions at the person's computer: requests on stdin, answers and events on stdout
//	modbee-vpn adapter    a session's network adapter, started by client with administrator rights
//
// site and client speak JSON lines on stdin and stdout with the program that started them and end with it.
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
	switch mode {
	case "site":
		if err := runSite(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "modbee-vpn:", err)
			os.Exit(1)
		}
		return
	case "client":
		os.Exit(runClient(os.Stdin, os.Stdout))
	case "adapter":
		os.Exit(runAdapter(os.Args[2:]))
	}
	fmt.Fprintln(os.Stderr, "usage: modbee-vpn site | client")
	os.Exit(2)
}

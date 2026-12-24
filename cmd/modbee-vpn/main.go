// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Command modbee-vpn is remote access to devices and their networks, for the programs that start it.
//
//	modbee-vpn client     sessions at the person's computer: requests on stdin, answers and events on stdout
//	modbee-vpn adapter    a session's network adapter, started by client with administrator rights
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
	case "client":
		os.Exit(runClient(os.Stdin, os.Stdout))
	case "adapter":
		os.Exit(runAdapter(os.Args[2:]))
	}
	fmt.Fprintln(os.Stderr, "usage: modbee-vpn client")
	os.Exit(2)
}

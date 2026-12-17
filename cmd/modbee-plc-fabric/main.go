// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// modbee-plc-fabric runs the protocols of a ModBee PLC project beside the PLC's Linux runtime, which starts it with
// one end of a socket pair as fd 3 (MODBEE_FABRIC_FD) and a folder of its own (MODBEE_FABRIC_DIR). It ends when the
// runtime closes the socket. `modbee-plc-fabric --protocols` lists the protocols it has.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/mod-bee/modbee-fabric/plc"
	_ "github.com/mod-bee/modbee-fabric/plc/roles"
)

var version = "dev"

func main() {
	log.SetFlags(0)
	log.SetPrefix("modbee-plc-fabric: ")
	if len(os.Args) == 2 && (os.Args[1] == "--protocols" || os.Args[1] == "--version") {
		if os.Args[1] == "--version" {
			fmt.Println(version)
			return
		}
		for _, p := range plc.Protocols() {
			fmt.Println(p)
		}
		return
	}
	fd, err := strconv.Atoi(os.Getenv("MODBEE_FABRIC_FD"))
	if err != nil || fd < 3 {
		log.Fatal("started without the runtime's connection (MODBEE_FABRIC_FD): the ModBee PLC runtime starts this program")
	}
	conn := os.NewFile(uintptr(fd), "runtime")
	if conn == nil {
		log.Fatalf("fd %d is not open", fd)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	h := plc.NewHost(conn, version, os.Getenv("MODBEE_FABRIC_DIR"))
	if err := h.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

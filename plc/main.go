// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package plc

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
)

// Version is the program's version, as Main was given it (a device's software revision: a PROFINET device's).
var Version = "dev"

// Main is modbee-plc-fabric: the program the PLC's Linux runtime starts with one end of a socket pair as fd 3
// (MODBEE_FABRIC_FD) and a folder of its own (MODBEE_FABRIC_DIR). It ends when the runtime closes the socket.
// `--protocols` lists the protocols registered (the roles imported into the program), `--version` its version.
//
// A program with more protocols (a package's drivers) is a main package that imports them beside
// github.com/mod-bee/modbee-fabric/plc/roles and calls Main.
func Main(version string) {
	Version = version
	log.SetFlags(0)
	log.SetPrefix("modbee-plc-fabric: ")
	// the driver host's own log: its warnings (a connection's comings and goings the roles log themselves)
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "--version":
			fmt.Println(version)
			return
		case "--protocols":
			for _, p := range Protocols() {
				fmt.Println(p)
			}
			return
		}
	}
	if len(os.Args) > 1 {
		log.Fatalf("no option %q: the ModBee PLC runtime starts this program (--protocols and --version tell what it is)", os.Args[1])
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
	h := NewHost(conn, version, os.Getenv("MODBEE_FABRIC_DIR"))
	if err := h.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

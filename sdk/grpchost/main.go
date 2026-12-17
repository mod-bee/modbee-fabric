// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

// Package grpchost serves a driver.Host over gRPC (driver.proto's DriverHost service): a driver plugin's process
// (Main, Families), or a server of the caller's own (Register).
package grpchost

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"google.golang.org/grpc"

	"github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/ipc"
)

// Main runs a driver host process: `--listen ENDPOINT [--data DIR]`, and the Reconnect flags (`--dial-timeout`,
// `--backoff-base`, `--backoff-cap`, `--stable-after`, `--max-dials`; each unset is the default). The agent starts it
// and stops it by closing its stdin. make builds the family's protocols (it gets the data directory, e.g. for an
// OPC UA client certificate).
func Main(family, version string, make func(dataDir string) []driver.Protocol) {
	listen, data := hostFlags()
	reconnect := reconnectFlags()
	flag.Parse()
	serve(family, version, *listen, reconnect(), make(*data))
}

// Families runs one program that holds several families, one per process: `--family NAME --listen ENDPOINT
// [--data DIR]` and Main's Reconnect flags. Each process serves the family it is started for, so a fault in one
// family's process leaves the others running.
func Families(version string, families map[string]func(dataDir string) []driver.Protocol) {
	family := flag.String("family", "", "the family this process serves")
	listen, data := hostFlags()
	reconnect := reconnectFlags()
	flag.Parse()
	build, ok := families[*family]
	if !ok {
		fmt.Fprintf(os.Stderr, "usage: %s --family %s --listen ENDPOINT [--data DIR]\n", os.Args[0], strings.Join(familyNames(families), "|"))
		os.Exit(2)
	}
	serve(*family, version, *listen, reconnect(), build(*data))
}

func familyNames(families map[string]func(string) []driver.Protocol) []string {
	names := make([]string, 0, len(families))
	for n := range families {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func hostFlags() (listen, data *string) {
	return flag.String("listen", "", "the endpoint to serve driver.proto on"), flag.String("data", "", "the gateway's data directory")
}

func serve(family, version, listen string, r driver.Reconnect, protocols []driver.Protocol) {
	if listen == "" {
		fmt.Fprintf(os.Stderr, "usage: %s --listen ENDPOINT [--data DIR]\n", os.Args[0])
		os.Exit(2)
	}
	l, err := ipc.Listen(listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "listen:", err)
		os.Exit(1)
	}
	srv := grpc.NewServer()
	host := driver.NewHostWith(family, version, r, protocols...)
	Register(srv, host)
	// The agent asks a host to stop by closing its stdin; a terminate signal asks the same. Every connection is closed
	// (within the agent's stop time) before open streams end with the process.
	stopping := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		stopping <- struct{}{}
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-signals
		stopping <- struct{}{}
	}()
	go func() {
		<-stopping
		host.CloseAll(driver.CloseWait)
		srv.Stop()
	}()
	fmt.Printf("driver host %s %s on %s\n", family, version, listen)
	if err := srv.Serve(l); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// reconnectFlags are the host's command-line settings for its Reconnect (unset = the default).
func reconnectFlags() func() driver.Reconnect {
	dial := flag.Duration("dial-timeout", driver.DefaultDialTimeout, "how long one dial of a device may take")
	base := flag.Duration("backoff-base", driver.DefaultBackoffBase, "a link's first wait before it dials again (jittered, doubling)")
	ceil := flag.Duration("backoff-cap", driver.DefaultBackoffCap, "the longest a link waits before it dials again")
	stable := flag.Duration("stable-after", driver.DefaultStableAfter, "how long a link stays up before its backoff starts again from the first wait")
	dials := flag.Int("max-dials", 0, "how many links dial at once (0 = from the CPU count)")
	return func() driver.Reconnect {
		return driver.Reconnect{DialTimeout: *dial, BackoffBase: *base, BackoffCap: *ceil, StableAfter: *stable, MaxDials: *dials}
	}
}

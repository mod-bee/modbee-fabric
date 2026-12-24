// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Command rig is the other parts of run.sh's containers: the server between the two ends, the device, and a machine on
// the device's network.
package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"

	"github.com/mod-bee/modbee-fabric/vpn"
)

func main() {
	switch os.Args[1] {
	case "server":
		join(os.Args[2], os.Args[3])
	case "site":
		site(os.Args[2], os.Args[3], os.Args[4:])
	case "machine":
		machine(os.Args[2])
	}
}

// join passes what comes in on one port on to whoever last sent to the other, both ways.
func join(a, b string) {
	var s [2]*net.UDPConn
	for i, p := range []string{a, b} {
		at, err := net.ResolveUDPAddr("udp4", ":"+p)
		if err != nil {
			log.Fatal(err)
		}
		if s[i], err = net.ListenUDP("udp4", at); err != nil {
			log.Fatal(err)
		}
	}
	var mu sync.Mutex
	var at [2]*net.UDPAddr
	pass := func(i int) {
		buf := make([]byte, 65536)
		for {
			n, from, err := s[i].ReadFromUDP(buf)
			if err != nil {
				log.Fatal(err)
			}
			mu.Lock()
			at[i] = from
			to := at[1-i]
			mu.Unlock()
			if to != nil {
				_, _ = s[1-i].WriteToUDP(buf[:n], to)
			}
		}
	}
	go pass(0)
	pass(1)
}

// site opens a session at the device for a person's public key and prints its own.
func site(server, person string, networks []string) {
	peer, err := vpn.ParseKey(person)
	if err != nil {
		log.Fatal(err)
	}
	k, err := vpn.NewKey()
	if err != nil {
		log.Fatal(err)
	}
	c := vpn.SiteConfig{Key: k, PeerKey: peer, Server: server, Address: netip.MustParseAddr("100.64.7.1"), PeerAddress: netip.MustParseAddr("100.64.7.2"), Logf: log.Printf}
	for _, n := range networks {
		c.Networks = append(c.Networks, vpn.Network{CIDR: n})
	}
	if _, err := vpn.NewSite(c); err != nil {
		log.Fatal(err)
	}
	fmt.Println(k.Public())
	select {}
}

// machine answers over HTTP and UDP on port 80, saying who asked.
func machine(name string) {
	u, err := net.ListenPacket("udp4", ":80")
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		b := make([]byte, 1500)
		for {
			_, from, err := u.ReadFrom(b)
			if err != nil {
				log.Fatal(err)
			}
			_, _ = u.WriteTo([]byte(name+" over udp\n"), from)
		}
	}()
	big := strings.Repeat("0123456789abcdef", 1<<16)
	log.Fatal(http.ListenAndServe(":80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			_, _ = w.Write([]byte(big))
			return
		}
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		fmt.Fprintf(w, "%s asked by %s\n", name, host)
	})))
}

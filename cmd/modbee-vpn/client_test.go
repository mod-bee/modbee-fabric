// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/vpn"
)

// joined is a server for one session: what comes in on one socket goes out of the other to whoever last sent there.
func joined(t *testing.T) (a, b string) {
	t.Helper()
	var s [2]*net.UDPConn
	for i := range s {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		s[i] = c
	}
	var mu sync.Mutex
	var at [2]*net.UDPAddr
	for i := range s {
		go func() {
			buf := make([]byte, 65536)
			for {
				n, from, err := s[i].ReadFromUDP(buf)
				if err != nil {
					return
				}
				mu.Lock()
				at[i] = from
				to := at[1-i]
				mu.Unlock()
				if to != nil {
					_, _ = s[1-i].WriteToUDP(buf[:n], to)
				}
			}
		}()
	}
	return s[0].LocalAddr().String(), s[1].LocalAddr().String()
}

func echoPort(t *testing.T) uint16 {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return uint16(l.Addr().(*net.TCPAddr).Port)
}

// ide is the program that starts `modbee-vpn client`: it writes lines and reads lines.
type ide struct {
	t      *testing.T
	c      *client
	in     *io.PipeWriter
	mu     sync.Mutex
	all    bytes.Buffer
	got    chan map[string]any
	events []map[string]any
	next   int
	ended  chan struct{}
}

func newIDE(t *testing.T, change func(*client)) *ide {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	i := &ide{t: t, c: newClient(outW), in: inW, got: make(chan map[string]any, 100), ended: make(chan struct{})}
	if change != nil {
		change(i.c)
	}
	go func() {
		i.c.serve(inR)
		i.c.end()
		outW.Close()
	}()
	go func() {
		defer close(i.ended)
		lines := bufio.NewScanner(outR)
		for lines.Scan() {
			i.mu.Lock()
			i.all.Write(append(lines.Bytes(), '\n'))
			i.mu.Unlock()
			m := map[string]any{}
			if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
				t.Errorf("not a line of JSON: %s", lines.Bytes())
			}
			i.got <- m
		}
	}()
	t.Cleanup(i.quit)
	return i
}

func (i *ide) quit() {
	i.in.Close()
	select {
	case <-i.ended:
	case <-time.After(20 * time.Second):
		i.t.Error("the client did not end with its input")
	}
}

func (i *ide) wait(what string, is func(map[string]any) bool) map[string]any {
	i.t.Helper()
	for n, e := range i.events {
		if is(e) {
			i.events = append(i.events[:n], i.events[n+1:]...)
			return e
		}
	}
	end := time.After(20 * time.Second)
	for {
		select {
		case m := <-i.got:
			if is(m) {
				return m
			}
			i.events = append(i.events, m)
		case <-end:
			i.t.Fatalf("no %s; got %v", what, i.events)
		}
	}
}

func (i *ide) write(cmd string, more map[string]any) int {
	i.next++
	m := map[string]any{"id": i.next, "cmd": cmd, "session": "s1"}
	for k, v := range more {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	_, _ = i.in.Write(append(b, '\n'))
	return i.next
}

func (i *ide) ask(cmd string, more map[string]any) map[string]any {
	i.t.Helper()
	id := i.write(cmd, more)
	return i.wait("answer to "+cmd, func(m map[string]any) bool { return m["id"] == float64(id) })
}

func (i *ide) ok(cmd string, more map[string]any) map[string]any {
	i.t.Helper()
	m := i.ask(cmd, more)
	if m["ok"] != true {
		i.t.Fatalf("%s: %v", cmd, m)
	}
	return m["result"].(map[string]any)
}

func (i *ide) refused(code, cmd string, more map[string]any) {
	i.t.Helper()
	if m := i.ask(cmd, more); m["ok"] != false || m["code"] != code || m["error"] == "" {
		i.t.Errorf("%s: want the code %s, got %v", cmd, code, m)
	}
}

func (i *ide) state(session, state string) map[string]any {
	i.t.Helper()
	return i.wait(session+" "+state, func(m map[string]any) bool {
		return m["event"] == "state" && m["session"] == session && m["state"] == state
	})
}

const device, person = "100.64.7.1", "100.64.7.2"

// site opens the other end of the session `name` and gives what `up` needs for it.
func (i *ide) site(name string, ports ...uint16) map[string]any {
	i.t.Helper()
	pub, err := vpn.ParseKey(i.ok("key", map[string]any{"session": name})["publicKey"].(string))
	if err != nil {
		i.t.Fatal(err)
	}
	a, b := joined(i.t)
	k, _ := vpn.NewKey()
	c := vpn.SiteConfig{Key: k, PeerKey: pub, Server: a, Address: netip.MustParseAddr(device), PeerAddress: netip.MustParseAddr(person)}
	for _, p := range ports {
		c.Ports = append(c.Ports, vpn.Port{Port: p})
	}
	s, err := vpn.NewSite(c)
	if err != nil {
		i.t.Fatal(err)
	}
	i.t.Cleanup(s.Close)
	return map[string]any{"session": name, "server": b, "peerKey": k.Public().String(), "address": person, "peerAddress": device, "networks": []string{}, "mode": "program"}
}

func echoes(t *testing.T, port any) {
	t.Helper()
	c, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%v", port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = c.Write([]byte("hello PLC"))
	b := make([]byte, 9)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "hello PLC" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestSessionsInsideTheProgram(t *testing.T) {
	i := newIDE(t, nil)
	p := echoPort(t)
	one, two := i.site("s1", p), i.site("s2", p)
	i.ok("up", one)
	i.ok("up", two)
	for _, s := range []string{"s1", "s2"} {
		i.state(s, stateConnecting)
		i.state(s, stateConnected)
		port := i.ok("forward", map[string]any{"session": s, "to": fmt.Sprintf("%s:%d", device, p)})["port"]
		echoes(t, port)
		st := i.ok("status", map[string]any{"session": s})
		if st["state"] != stateConnected || st["received"].(float64) == 0 || st["sent"].(float64) == 0 || len(st["forwards"].([]any)) != 1 {
			t.Errorf("status %v", st)
		}
		i.refused(codePort, "forward", map[string]any{"session": s, "to": device + ":1", "port": port})
		i.ok("unforward", map[string]any{"session": s, "port": port})
		if _, err := net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%v", port)); err == nil {
			t.Error("a port that is no longer forwarded is open")
		}
		i.refused(codePort, "unforward", map[string]any{"session": s, "port": port})
	}
	i.refused(codeAlreadyUp, "up", one)
	i.refused(codeOutside, "forward", map[string]any{"to": "192.168.1.10:502"})
	i.refused(codeBadRequest, "forward", map[string]any{"to": "plc:502"})
	i.ok("down", nil)
	if e := i.state("s1", stateEnded); e["code"] != codeClosed || e["reason"] == "" {
		t.Errorf("ended: %v", e)
	}
	i.refused(codeNoSession, "status", nil)
	// The other goes with the program that started this one.
	i.in.Close()
	i.state("s2", stateEnded)
}

func TestWhatIsAskedWronglyIsSaidPlainly(t *testing.T) {
	i := newIDE(t, nil)
	i.refused(codeNoSession, "up", map[string]any{"mode": "program"})
	i.refused(codeNoSession, "down", nil)
	i.refused(codeBadRequest, "dance", nil)
	i.refused(codeBadRequest, "key", map[string]any{"session": ""})
	good := i.site("s1")
	i.refused(codeNotUp, "forward", map[string]any{"to": device + ":80"})
	for k, v := range map[string]any{"mode": "both", "peerKey": "x", "server": "", "address": "::1", "peerAddress": "", "networks": []string{"192.168.1.0/33"}} {
		bad := map[string]any{}
		for a, b := range good {
			bad[a] = b
		}
		bad[k] = v
		i.refused(codeBadRequest, "up", bad)
	}
	_, _ = i.in.Write([]byte("not json\n"))
	i.wait("answer to rubbish", func(m map[string]any) bool { return m["id"] == nil && m["code"] == codeBadRequest })
	// A session asked for wrongly can still be opened.
	i.ok("up", good)
	i.state("s1", stateConnected)
}

// inProcess holds the adapter in this process, as the elevated one does; `open` opens it.
func inProcess(open func(vpn.ClientConfig) (tunnel, error), held *sync.WaitGroup) starter {
	return func(_ context.Context, _ string, args []string) <-chan error {
		ended := make(chan error, 1)
		held.Go(func() { ended <- holdAdapter(args[2], args[4], open) })
		return ended
	}
}

func unprivileged(start starter) func(*client) {
	return func(c *client) { c.rights, c.start = func() bool { return false }, start }
}

func TestAnAdapterHeldByAnotherProcess(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	var held sync.WaitGroup
	var given vpn.ClientConfig
	open := func(c vpn.ClientConfig) (tunnel, error) {
		given = c
		l, _, err := openProgram(c)
		if err != nil {
			return nil, err
		}
		l.name = "modbee0"
		return l, nil
	}
	i := newIDE(t, unprivileged(inProcess(open, &held)))
	up := i.site("s1")
	up["mode"], up["networks"] = "adapter", []string{"198.51.100.0/24"}
	if r := i.ok("up", up); r["adapter"] != "modbee0" {
		t.Errorf("up: %v", r)
	}
	i.state("s1", stateConnecting)
	i.state("s1", stateConnected)
	if given.Key == (vpn.Key{}) || given.Networks[0].CIDR != "198.51.100.0/24" || given.AllowOverlap {
		t.Errorf("the adapter process was given %+v", given)
	}
	if st := i.ok("status", nil); st["adapter"] != "modbee0" || st["received"].(float64) == 0 {
		t.Errorf("status %v", st)
	}
	if left, _ := os.ReadDir(os.Getenv("XDG_RUNTIME_DIR")); len(left) != 0 {
		t.Errorf("the secret is still on the disk: %v", left)
	}
	i.mu.Lock()
	if strings.Contains(i.all.String(), given.Key.String()) {
		t.Error("the session's key was printed")
	}
	i.mu.Unlock()
	i.ok("down", nil)
	i.state("s1", stateEnded)
	held.Wait()
}

func TestAnAdapterProcessThatFailsOrStops(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	var held sync.WaitGroup
	overlap := func(vpn.ClientConfig) (tunnel, error) {
		return nil, &vpn.OverlapError{Network: "10.0.0.0/8", Own: "10.1.0.0/16", On: "eth0"}
	}
	i := newIDE(t, unprivileged(inProcess(overlap, &held)))
	up := i.site("s1")
	up["mode"] = "adapter"
	if m := i.ask("up", up); m["code"] != codeOverlap || m["network"] != "10.0.0.0/8" || m["own"] != "10.1.0.0/16" || m["on"] != "eth0" {
		t.Errorf("overlap: %v", m)
	}
	held.Wait()
	refused := func(_ context.Context, _ string, _ []string) <-chan error {
		c := make(chan error, 1)
		c <- failed(codeNeedsAdmin, "refused")
		return c
	}
	i.c.start = refused
	i.refused(codeNeedsAdmin, "up", up)

	// The adapter is taken away under the session.
	gone := make(chan struct{})
	i.c.start = inProcess(func(c vpn.ClientConfig) (tunnel, error) {
		l, _, err := openProgram(c)
		l.done = gone
		return l, err
	}, &held)
	i.ok("up", up)
	i.state("s1", stateConnected)
	close(gone)
	if e := i.state("s1", stateEnded); e["code"] != codeAdapter {
		t.Errorf("ended: %v", e)
	}
	held.Wait()
	i.refused(codeNoSession, "status", nil)
}

func TestAPromptNobodyAnswersCanBeClosed(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	asked, away := make(chan struct{}), make(chan struct{})
	i := newIDE(t, unprivileged(func(ctx context.Context, _ string, _ []string) <-chan error {
		close(asked)
		context.AfterFunc(ctx, func() { close(away) })
		return make(chan error)
	}))
	up := i.site("s1")
	up["mode"] = "adapter"
	id := i.write("up", up)
	<-asked
	i.ok("down", nil)
	if m := i.wait("answer to up", func(m map[string]any) bool { return m["id"] == float64(id) }); m["code"] != codeCancelled {
		t.Errorf("up: %v", m)
	}
	select {
	case <-away:
	case <-time.After(5 * time.Second):
		t.Error("the prompt is still there")
	}
}

func TestTheAdapterProcessChecksWhatItIsGiven(t *testing.T) {
	k, _ := vpn.NewKey()
	p, _ := vpn.NewKey()
	good := func() note {
		return note{Key: k.String(), Setup: &setup{Server: "203.0.113.5:51820", PeerKey: p.Public().String(), Address: person, PeerAddress: device, Networks: []string{"10.0.0.0/8"}}}
	}
	opened := errors.New("opened")
	open := func(vpn.ClientConfig) (tunnel, error) { return nil, opened }
	if _, err := openNote(good(), open); err != opened {
		t.Fatalf("a good session: %v", err)
	}
	for name, spoil := range map[string]func(*note){
		"nothing":        func(n *note) { n.Setup = nil },
		"no key":         func(n *note) { n.Key = "" },
		"a zero key":     func(n *note) { n.Key = vpn.Key{}.String() },
		"a server name":  func(n *note) { n.Setup.Server = "vpn.example.com:51820" },
		"a peer key":     func(n *note) { n.Setup.PeerKey = "AAAA" },
		"its own key":    func(n *note) { n.Setup.PeerKey = k.Public().String() },
		"an address":     func(n *note) { n.Setup.Address = person + "/8" },
		"a peer address": func(n *note) { n.Setup.PeerAddress = "::1" },
		"a network":      func(n *note) { n.Setup.Networks = []string{"10.0.0.0/8; reboot"} },
	} {
		n := good()
		spoil(&n)
		if _, err := openNote(n, open); err == nil || err == opened {
			t.Errorf("%s was taken", name)
		}
	}
	for _, control := range []string{"", "192.168.1.5:4000", "localhost:4000", "0.0.0.0:4000"} {
		if err := holdAdapter(control, "/dev/null", open); err == nil {
			t.Errorf("control %q was taken", control)
		}
	}
}

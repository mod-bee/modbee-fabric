// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package adsserver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/client"

	"github.com/mod-bee/modbee-fabric/protocols/ads"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const controllerID = "198.51.100.5.1.1"

// controller is one as TwinCAT is: it has one connection for each partner, answers on it (from the PLC at plc), and its
// own program asks the partner on it.
type controller struct {
	ln      net.Listener
	plc     string
	mu      sync.Mutex
	line    net.Conn
	program net.Conn
}

const programPort = 350

func frames(r io.Reader, each func(b []byte)) {
	head := make([]byte, 6)
	for {
		if _, err := io.ReadFull(r, head); err != nil {
			return
		}
		b := make([]byte, 6+binary.LittleEndian.Uint32(head[2:]))
		copy(b, head)
		if _, err := io.ReadFull(r, b[6:]); err != nil {
			return
		}
		each(b)
	}
}

func (c *controller) toLine(b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.line != nil {
		_, _ = c.line.Write(b)
	}
}

func (c *controller) serve() {
	for {
		line, err := c.ln.Accept()
		if err != nil {
			return
		}
		plc, err := net.Dial("tcp", c.plc)
		if err != nil {
			_ = line.Close()
			return
		}
		c.mu.Lock()
		if c.line != nil {
			_ = c.line.Close()
		}
		c.line = line
		c.mu.Unlock()
		go frames(plc, c.toLine)
		go func() {
			defer plc.Close()
			frames(line, func(b []byte) {
				if binary.LittleEndian.Uint16(b[12:]) != programPort {
					_, _ = plc.Write(b)
					return
				}
				c.mu.Lock()
				p := c.program
				c.mu.Unlock()
				if p != nil {
					_, _ = p.Write(b)
				}
			})
		}()
	}
}

// asks is the controller's program as a client of this gateway.
func (c *controller) asks(t *testing.T) *client.Client {
	t.Helper()
	local, _ := ams.ParseNetID(controllerID)
	cl, err := client.Dial(t.Context(), "192.0.2.1:48898", client.WithLocalAddr(ams.Addr{NetID: local, Port: programPort}), client.WithRequestTimeout(3*time.Second),
		client.WithDialer(func(context.Context, string, string) (net.Conn, error) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			defer ln.Close()
			mine, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				return nil, err
			}
			its, err := ln.Accept()
			c.mu.Lock()
			c.program = its
			c.mu.Unlock()
			go frames(its, c.toLine)
			return mine, err
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}

// A controller that the driver reads asks this server at the same time, on the driver's own connection.
func TestAControllerIsReadAndReadsAtOnce(t *testing.T) {
	theirs := config(1, Point{TagID: "speed", Name: "MAIN.fSpeed", Type: "REAL", Writable: true})
	theirs.NetID, theirs.Name = controllerID, "Controller"
	theirs.Clients = []Client{{Address: "127.0.0.1", NetID: deviceID}}
	plc, _, plcAt := start(t, theirs)
	plc.SetValues(values()[:1])

	ours := config(1, points...)
	ours.Clients = nil
	s, d, _ := start(t, ours)
	s.SetValues(values())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &controller{ln: ln, plc: plcAt}
	t.Cleanup(func() { _ = ln.Close() })
	go c.serve()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	cfg, _ := json.Marshal(map[string]any{"host": "127.0.0.1", "port": json.Number(port), "targetAmsNetId": controllerID, "sourceAmsNetId": deviceID, "timeoutMs": 3000})
	conn, err := ads.New().Dial(t.Context(), string(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	item := &pb.Item{ItemId: 1, Address: "MAIN.fSpeed", WireType: pb.WireType_FLOAT32, Count: 1, BitIndex: -1}
	read := func() {
		t.Helper()
		if v, err := conn.Read(t.Context(), []*pb.Item{item}); err != nil || v[0].GetD() != 12.5 || v[0].GetQuality() != drv.QualityGood {
			t.Fatalf("the controller's own: %v, %v", v, err)
		}
	}
	read()

	program := c.asks(t)
	gateway := plcOf(program)
	if v, err := client.Read[any](t.Context(), gateway, "MAIN.nStarts"); err == nil {
		t.Fatalf("it was not let in, and read %v", v)
	}
	if st := s.Status(); st.TurnedAway == nil || st.TurnedAway.Address != "127.0.0.1" || st.TurnedAway.NetID != controllerID && st.TurnedAway.NetID != "" {
		t.Fatalf("turned away: %+v", st.TurnedAway)
	}
	read()

	ours.Version, ours.Clients = 2, []Client{{Address: "127.0.0.1", NetID: controllerID}}
	if err := s.SetConfig(ours); err != nil {
		t.Fatal(err)
	}
	s.SetValues(values())
	time.Sleep(1200 * time.Millisecond)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				if v, err := client.Read[int32](t.Context(), gateway, "MAIN.nStarts"); err != nil || v != 42 {
					t.Errorf("the gateway's: %v, %v", v, err)
					return
				}
			}
		})
	}
	for range 200 {
		read()
	}
	wg.Wait()
	if err := client.Write(t.Context(), gateway, "MAIN.fSpeed", float32(33)); err != nil {
		t.Fatal(err)
	}
	d.set(func() {
		if len(d.took) != 1 || d.took[0] != "speed=33 by 127.0.0.1, AMS "+controllerID {
			t.Errorf("written: %v", d.took)
		}
	})
	if st := s.Status(); len(st.Clients) != 1 || st.Clients[0].NetID != controllerID {
		t.Errorf("clients: %+v", st.Clients)
	}
	seen := make(chan int32, 10)
	h, err := client.Open[int32](t.Context(), gateway, "MAIN.nStarts")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.Subscribe(t.Context(), client.SubscribeRequest{Cycle: 10 * time.Millisecond}, func(x client.TypedSample[int32]) { seen <- x.Value }); err != nil {
		t.Fatal(err)
	}
	if v := <-seen; v != 42 {
		t.Errorf("subscribed: %d", v)
	}
	read()

	// Switched off, the server is not there: the program is told at once, and the driver reads on.
	s.Stop()
	begun := time.Now()
	for range 3 {
		if _, err := client.Read[any](t.Context(), gateway, "MAIN.nStarts"); err == nil {
			t.Error("a server that is off answered")
		}
	}
	if took := time.Since(begun); took > 5*time.Second {
		t.Errorf("no answer for %v", took)
	}
	read()
}

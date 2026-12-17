// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

//go:build rig

// The driver against edge/rig/sim/serial_text_sim.py, started here (python3, standard library only): a scale that
// streams ST,GS,+0012.345,kg and answers commands, on TCP sockets and on pseudo-terminals.
//
//	go test -tags rig ./internal/serialtext/ -v
package serialtext

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"

	testrig "github.com/mod-bee/modbee-fabric/internal/rig"
)

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type simulator struct {
	streamPort, pollPort int
	streamTTY, pollTTY   string
}

func startSim(t *testing.T) simulator {
	t.Helper()
	dir := t.TempDir()
	s := simulator{freePort(t), freePort(t), filepath.Join(dir, "stream"), filepath.Join(dir, "poll")}
	script := testrig.File(t, "sim/serial_text_sim.py")
	cmd := exec.Command("python3", script, "--stream-port", fmt.Sprint(s.streamPort), "--poll-port", fmt.Sprint(s.pollPort),
		"--stream-link", s.streamTTY, "--poll-link", s.pollTTY)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Skipf("python3: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); !strings.HasPrefix(line, "ready") {
		t.Fatalf("the simulator did not start: %q", line)
	}
	return s
}

func cfg(t *testing.T, m map[string]any) *conn {
	t.Helper()
	raw, _ := json.Marshal(m)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := New().Dial(ctx, string(raw))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.(*conn)
}

func lines(t *testing.T, s simulator) map[string]map[string]map[string]any {
	return map[string]map[string]map[string]any{
		"tcp": {"stream": {"transport": "tcp", "host": "127.0.0.1", "port": s.streamPort}, "poll": {"transport": "tcp", "host": "127.0.0.1", "port": s.pollPort}},
		"tty": {"stream": {"transport": "serial", "serialPort": s.streamTTY, "baudRate": 19200}, "poll": {"transport": "serial", "serialPort": s.pollTTY, "baudRate": 19200}},
	}
}

func with(base map[string]any, kv map[string]any) map[string]any {
	out := map[string]any{"timeoutMs": 2000}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range kv {
		out[k] = v
	}
	return out
}

func good(t *testing.T, v *pb.Value) any {
	t.Helper()
	if v.GetQuality() != drv.QualityGood {
		t.Fatalf("item %d: quality %d", v.GetItemId(), v.GetQuality())
	}
	x, _ := drv.FromValue(v)
	return x
}

func TestRigListenAndPoll(t *testing.T) {
	s := startSim(t)
	for name, set := range lines(t, s) {
		t.Run(name+"/listen", func(t *testing.T) {
			c := cfg(t, with(set["stream"], map[string]any{"mode": "listen", "staleMs": 1200}))
			if id, err := c.Identity(context.Background()); err != nil || !strings.Contains(id, "sent") {
				t.Fatalf("identity: %q %v", id, err)
			}
			weight := item(1, "when:^ST,|field:3", pb.WireType_FLOAT64)
			unit := item(2, "when:^ST,|slice:17:2", pb.WireType_STRING)
			status := item(3, "when:^STATUS|regex:STATUS (\\w+)", pb.WireType_STRING)
			never := item(4, "when:^NEVER|line", pb.WireType_STRING)
			var w float64
			eventually(t, "a weight", func() bool {
				v, err := c.Read(context.Background(), []*pb.Item{weight})
				if err != nil || v[0].GetQuality() != drv.QualityGood {
					return false
				}
				x, _ := drv.FromValue(v[0])
				w, _ = x.(float64)
				return true
			})
			if w < 12.3 || w > 12.4 {
				t.Errorf("weight %v", w)
			}
			eventually(t, "a status", func() bool { return read(t, c, status)[0].GetQuality() == drv.QualityGood })
			v := read(t, c, weight, unit, status, never)
			if good(t, v[1]) != "kg" || good(t, v[2]) != "READY" || v[3].GetQuality() != drv.QualityBad {
				t.Errorf("unit/status/never: %v", v)
			}
			// the status arrives every 2 s; with a 1.2 s stale time it must read stale between two of them
			stale := false
			for end := time.Now().Add(6 * time.Second); time.Now().Before(end) && !stale; time.Sleep(20 * time.Millisecond) {
				stale = read(t, c, status)[0].GetQuality() == drv.QualityStale
			}
			if !stale {
				t.Error("the status never went stale")
			}
		})
		t.Run(name+"/poll", func(t *testing.T) {
			c := cfg(t, with(set["poll"], map[string]any{"mode": "poll", "pingRequest": `T\r`}))
			if id, err := c.Identity(context.Background()); err != nil || !strings.Contains(id, "T=23.5C") {
				t.Fatalf("identity: %q %v", id, err)
			}
			v := read(t, c, item(1, "ask:W\\r|field:3", pb.WireType_FLOAT64), item(2, "ask:T\\r|regex:T=([-0-9.]+)C", pb.WireType_FLOAT32),
				item(3, "ask:E\\r|line", pb.WireType_FLOAT64), item(4, "ask:E\\r|line", pb.WireType_STRING))
			if w := good(t, v[0]).(float64); w < 12.3 || w > 12.4 {
				t.Errorf("weight %v", w)
			}
			if good(t, v[1]) != 23.5 || v[2].GetQuality() != drv.QualityBad || good(t, v[3]) != "ERR NO STABLE WEIGHT" {
				t.Errorf("temperature / no number: %v", v)
			}
			ack := func(addr string, w pb.WireType, val *pb.Value) *pb.WriteStatus {
				st, err := write(c, addr, w, val)
				if err != nil {
					t.Fatal(err)
				}
				return st
			}
			if st := ack("send:SP {value}\\r|init:0|expect:^OK SP=", pb.WireType_INT32, &pb.Value{V: &pb.Value_I{I: 321}}); !st.Ok {
				t.Fatalf("setpoint write: %v", st)
			}
			if sp := read(t, c, item(5, "ask:SP?\\r|regex:SP=(.+)", pb.WireType_INT32), item(9, "send:SP {value}\\r|init:0|expect:^OK SP=", pb.WireType_INT32)); good(t, sp[0]) != int64(321) || good(t, sp[1]) != int64(321) {
				t.Errorf("setpoint read back: %v", sp)
			}
			if st := ack("send:LAMP {value}\\r|init:0|expect:^OK LAMP=", pb.WireType_BOOL, &pb.Value{V: &pb.Value_B{B: true}}); !st.Ok {
				t.Fatalf("lamp: %v", st)
			}
			if st := ack("send:NAME {value}\\r|expect:^OK NAME=Dock 2$", pb.WireType_STRING, &pb.Value{V: &pb.Value_S{S: "Dock 2"}}); !st.Ok {
				t.Fatalf("name: %v", st)
			}
			if st := ack("send:BOGUS {value}\\r|expect:^OK", pb.WireType_INT32, &pb.Value{V: &pb.Value_I{I: 1}}); st.Ok || !strings.Contains(st.Error, "acknowledge") {
				t.Errorf("a command the device answers ERR must not read as acknowledged: %v", st)
			}
		})
	}
}

func TestRigNothingListening(t *testing.T) {
	if _, err := New().Dial(context.Background(), fmt.Sprintf(`{"transport":"tcp","host":"127.0.0.1","port":%d,"timeoutMs":500}`, freePort(t))); err == nil || !strings.Contains(err.Error(), "cannot connect") {
		t.Errorf("tcp: %v", err)
	}
	if _, err := New().Dial(context.Background(), `{"transport":"serial","serialPort":"/dev/ttyNOPE0"}`); err == nil || !strings.Contains(err.Error(), "cannot open the serial port") {
		t.Errorf("serial: %v", err)
	}
}

// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// A line closed while its device owes an answer is reset, which drops what the system still holds to send; one whose
// device answered is closed in order.
func TestALineClosedUnansweredTakesBackWhatIsInIt(t *testing.T) {
	for _, c := range []struct {
		name     string
		answered bool
	}{{"unanswered", false}, {"answered", true}} {
		t.Run(c.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			line, err := DialContext(context.Background(), "tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			device, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer device.Close()
			_ = device.SetDeadline(time.Now().Add(5 * time.Second))
			b := make([]byte, 8)
			if _, err := line.Write([]byte("write")); err != nil {
				t.Fatal(err)
			}
			if _, err := device.Read(b); err != nil {
				t.Fatal(err)
			}
			if c.answered {
				_, _ = device.Write([]byte("done"))
				if _, err := line.Read(b); err != nil {
					t.Fatal(err)
				}
			}
			_ = line.Close()
			if _, err := device.Read(b); (err == io.EOF) != c.answered {
				t.Fatalf("the device sees %v", err)
			}
		})
	}
}

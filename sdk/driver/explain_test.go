// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

func TestTheUsualNetworkFailuresAreWordedByKey(t *testing.T) {
	// Nothing listens on a port just freed.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	_, refused := net.DialTimeout("tcp", addr, time.Second)
	if key, values := Explain(fmt.Errorf("modbus: %w", refused)); key != "refused" || values["address"] != addr {
		t.Fatalf("refused: %q %v (%v)", key, values, refused)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx.Done()
	if key, _ := Explain(ctx.Err()); key != "timeout" {
		t.Fatalf("timeout: %q", key)
	}

	_, missing := os.Open("/dev/ttyUSB-not-here")
	if key, values := Explain(missing); key != "no-such-device" || values["path"] != "/dev/ttyUSB-not-here" {
		t.Fatalf("no device: %q %v", key, values)
	}

	if key, values := Explain(&net.DNSError{Name: "plc.invalid", Err: "no such host", IsNotFound: true}); key != "no-such-host" || values["host"] != "plc.invalid" {
		t.Fatalf("dns: %q %v", key, values)
	}
}

func TestADriversOwnProblemKeepsItsKeyAndItsDetail(t *testing.T) {
	p := &Problem{Key: "refused", Values: map[string]string{"address": "10.0.0.5:502"}, Err: errors.New("exception 0x0B")}
	if key, values := Explain(fmt.Errorf("read: %w", p)); key != "refused" || values["address"] != "10.0.0.5:502" {
		t.Fatalf("%q %v", key, values)
	}
	if p.Error() != "exception 0x0B" {
		t.Fatal(p.Error())
	}
	if key, _ := Explain(errors.New("illegal data address")); key != "" {
		t.Fatalf("an error of no known kind has no key, got %q", key)
	}
}

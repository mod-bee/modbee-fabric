// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-serial"
)

// A serial line's flow control and RS-485 mode, from the connection's fields, reach the port layer's config.
func TestASerialLineTakesFlowControlAndRS485(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"transport":"serial","serialPort":"/dev/ttyS2","baudRate":19200,"parity":"even",
		"flowControl":"rts-cts","rs485":false}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if sc := serialConfig(cfg.line()); sc.FlowControl != serial.FlowRTSCTS || sc.BaudRate != 19200 || sc.Parity != serial.ParityEven || sc.RS485.Enabled {
		t.Fatalf("RTS/CTS line: %+v", sc)
	}
	if err := json.Unmarshal([]byte(`{"flowControl":"none","rs485":true,"rs485RtsOnSend":"low","rs485DelayAfterSendMs":4}`), &cfg); err != nil {
		t.Fatal(err)
	}
	want := serial.RS485Config{Enabled: true, RtsHighDuringSend: false, RtsHighAfterSend: false, DelayRtsAfterSend: 4 * time.Millisecond}
	if sc := serialConfig(cfg.line()); sc.FlowControl != serial.FlowNone || sc.RS485 != want {
		t.Fatalf("RS-485 line: %+v", sc)
	}
	if _, err := transportOf(context.Background(), &cfg); err != nil {
		t.Fatalf("a valid serial line refused: %v", err)
	}
	cfg.FlowControl = "hardware"
	if _, err := transportOf(context.Background(), &cfg); err == nil || !strings.Contains(err.Error(), "flow control") {
		t.Fatalf("an unknown flow control: %v", err)
	}
}

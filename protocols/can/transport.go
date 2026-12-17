// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package can

import (
	"errors"
	"fmt"

	"github.com/mod-bee/modbee-fabric/protocols/canlink"
)

// Config is a CAN connection's config bag (edge-contract FIELD_PROTOCOLS 'can').
type Config struct {
	// Link is the bus: a SocketCAN interface, or an slcan adapter on a serial port or behind a serial server.
	canlink.Link
	// SamplePoint (tenths of a percent, 0: the driver's) and RestartMs (restart after bus-off, 0: as it is) are a
	// managed controller's; ManageInterface: the gateway sets the SocketCAN interface's bitrate and modes, brings it
	// up, and restarts it after bus-off (admin.go; the CAN driver's CAP_NET_ADMIN).
	SamplePoint     int  `json:"samplePoint"`
	RestartMs       int  `json:"restartMs"`
	ManageInterface bool `json:"manageInterface"`
	// Frames: "classic" (CAN 2.0), "fd" (CAN FD as well) or "xl" (CAN XL as well; SocketCAN, Linux 6.2 or later).
	Frames string `json:"frames"`
	// BRS: CAN FD frames written switch to the data bitrate.
	BRS bool `json:"brs"`
	// ListenOnly: nothing is sent on the bus (no writes, no ISO-TP flow control; an slcan adapter opened with "L").
	ListenOnly bool `json:"listenOnly"`
	// RemoteRequest: a read asks for its frames with a remote frame (RTR), a subscription at its period.
	RemoteRequest bool `json:"remoteRequest"`
	// ISOTPPadding pads ISO-TP frames to their full length; ISOTPFD sends ISO-TP messages in CAN FD frames.
	ISOTPPadding bool `json:"isotpPadding"`
	ISOTPFD      bool `json:"isotpFD"`
	// Database: a CAN database (DBC, KCD or AUTOSAR ARXML) whose messages' signals points name.
	Database  string `json:"database"`
	TimeoutMs int    `json:"timeoutMs"`
	// StaleMs: a value whose frame is older than this reads as stale (0: never - for frames sent only on change).
	StaleMs   int    `json:"staleMs"`
	ByteOrder string `json:"byteOrder"`
}

func (c *Config) check() error {
	switch c.Frames {
	case "":
		c.Frames = "classic"
	case "classic", "fd", "xl":
	default:
		return fmt.Errorf("frames is classic, fd or xl, not %q", c.Frames)
	}
	if err := c.Link.Check(c.Frames); err != nil {
		return err
	}
	if c.ISOTPFD && c.Frames == "classic" {
		return errors.New("ISO-TP in CAN FD frames needs the connection's frames to be fd or xl")
	}
	if c.SamplePoint < 0 || c.SamplePoint > 999 {
		return fmt.Errorf("samplePoint is in tenths of a percent, 0 (the driver's) to 999, not %d", c.SamplePoint)
	}
	if c.RestartMs < 0 {
		return errors.New("restartMs is 0 (as the interface is) or more")
	}
	if c.SocketCAN() && !c.ManageInterface && (c.Bitrate != 0 || c.DataBitrate != 0 || c.SamplePoint != 0 || c.RestartMs != 0) {
		return fmt.Errorf("the gateway sets %s's bitrate, sample point and restart-ms only when it manages the interface (manageInterface)", c.Interface)
	}
	if !c.SocketCAN() && (c.ManageInterface || c.SamplePoint != 0 || c.RestartMs != 0) {
		return errors.New("an slcan adapter is set by its bitrate and data bitrate alone (manageInterface, samplePoint and restartMs are a SocketCAN interface's)")
	}
	if c.StaleMs < 0 {
		return errors.New("staleMs is 0 (never) or more")
	}
	switch c.ByteOrder {
	case "", "little", "big":
	default:
		return fmt.Errorf("byteOrder is little or big, not %q", c.ByteOrder)
	}
	return nil
}

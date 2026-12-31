// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package adsserver is an ADS device (northbound): tags shown as the variables of a TwinCAT PLC, by the names and types an
// administrator gives them. A Beckhoff controller, TwinCAT itself or any ADS client browses them, reads and writes them by
// name, handle or address, one or many to a request, and is told of their changes.
//
// ADS has no quality: a read of a value that is not good (or while the values from core stopped) is refused with
// adscodec.CodeNotReady, and so is the read of one that does not fit its type; it is never cut. A client's write is
// carried out by the Writer first, and the variable takes the value (the device's read-back) only when that was done; the
// answer waits for it. A variable that is not writable refuses it before the Writer is asked.
//
// Only the clients of the config are let in. ADS has neither a sign-in nor encryption: a client is known by the network
// address it connects from and the AMS Net ID it says it has, which keeps out mistakes and not an attacker on the network.
//
// The state clients read is Run or Stop as SetState says; a client cannot change it, nor reach files, services of the
// system or methods.
package adsserver

import (
	"context"

	"github.com/otfabric/go-ads/adscodec"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// DefaultAMSPort is the first PLC of TwinCAT 3, where clients look for variables.
const DefaultAMSPort = 851

// Config is what the server serves. A new one is taken while clients are connected: a variable whose name and type stay
// keeps its handles and subscriptions, the others' are ended, and clients see the change as TwinCAT shows an online change
// (TwinCAT_SystemInfoVarList._AppInfo.OnlineChangeCnt counts on). A new NetID, AMSPort, Name, Clients or MaxClients starts
// the server again: every client reconnects.
type Config struct {
	Version int `json:"version"`
	// NetID is the device's AMS Net ID, six numbers with dots ("192.168.1.20.1.1"); clients have it in their route.
	NetID string `json:"netId"`
	// AMSPort is the PLC's port in that device; 0: DefaultAMSPort.
	AMSPort int `json:"amsPort"`
	// Name is the device's name, as clients read it (at most 15 characters are shown).
	Name string `json:"name"`
	// Clients are who is let in; none: nobody.
	Clients []Client `json:"clients"`
	// MaxClients is how many are connected at once; 0: 32.
	MaxClients int     `json:"maxClients"`
	Points     []Point `json:"points"`
}

// Client is one that may connect: both have to be right.
type Client struct {
	// Address is the IP address it connects from.
	Address string `json:"address"`
	// NetID is its AMS Net ID.
	NetID string `json:"netId"`
}

// Point is a tag as a variable.
type Point struct {
	TagID string `json:"tagId"`
	// Name is the variable, with the program or the list it is in: MAIN.stMotor.fCurrent, GVL.aValues[3]. Two names that
	// differ in capitals only are one, and one name cannot be a part of another (MAIN.stMotor beside MAIN.stMotor.fCurrent).
	Name string `json:"name"`
	// Type is the IEC type clients see, and the value's layout: one of Types.
	//   TIME is 32 bits: its value is a whole number of milliseconds. LTIME is 64 bits: a whole number of nanoseconds. Both
	//   are as protocols/ads reads them. What a type cannot hold, 49.7 days and up or below 0 for a TIME, reads as not good.
	//   DATE, TIME_OF_DAY and DATE_AND_TIME take and give text: 2026-12-31, 14:30:00, 2026-12-31T14:30:00Z.
	Type string `json:"type"`
	// StringLength is the declared length of a STRING or WSTRING; 0: 80, as in TwinCAT.
	StringLength int `json:"stringLength"`
	// Count is the elements of an array, shown as ARRAY [0..Count-1] OF Type: the tag's value is a list of as many. 0 or 1:
	// one value. A client that writes one element writes the whole list with it changed.
	Count int `json:"count"`
	// Writable lets clients write it.
	Writable bool `json:"writable"`
	// Comment is shown to people who browse.
	Comment string `json:"comment"`
	// Path is the tag's own name, for messages.
	Path string `json:"path"`
}

// Types are the types a Point can have.
var Types = []string{
	"BOOL", "BYTE", "WORD", "DWORD", "LWORD", "SINT", "USINT", "INT", "UINT", "DINT", "UDINT", "LINT", "ULINT",
	"REAL", "LREAL", "STRING", "WSTRING", "TIME", "LTIME", "DATE", "TIME_OF_DAY", "DATE_AND_TIME",
}

// Writer carries out a client's write.
type Writer interface {
	// Write writes a value; client is who asks ("192.168.1.5, AMS 192.168.1.5.1.1"). It answers adscodec.CodeOK with what the
	// device then holds (nil: what was written), or the code the client gets and why, which is only logged.
	Write(ctx context.Context, tagID string, value any, client string) (readBack *northbound.Value, code adscodec.ReturnCode, err error)
}

// The server has the calls of the other servers of this library:
//
//	New(w Writer, log func(format string, a ...any)) *Server
//	(*Server) SetConfig(Config) error                        // refused whole when a point cannot be served, the one before stays
//	(*Server) Start(ctx, addr string) (net.Addr, error)      // ":48898"; a port that is taken says so
//	(*Server) SetValues([]northbound.Value)                  // the first call has to hold them all
//	(*Server) SetStale()                                     // the values stopped: every read is refused until the next SetValues
//	(*Server) SetState(run bool)                             // what ReadState says; Run until it is called
//	(*Server) Status() northbound.Status
//	(*Server) Disconnect(id string) error                    // ends one client's connection
//	(*Server) Version() int
//	(*Server) Stop()

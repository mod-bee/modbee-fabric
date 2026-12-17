// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import "github.com/mod-bee/modbee-fabric/protocols/ocppmsg"

// The central system's names for the message helpers it shares with the charging station role (ocppmsg).

// Versions is every version the gateway offers, newest first.
var Versions = ocppmsg.Versions

type doc = ocppmsg.Doc

var (
	actions          = ocppmsg.Actions
	sentBy           = ocppmsg.SentBy
	validateRequest  = ocppmsg.ValidateRequest
	validateResponse = ocppmsg.ValidateResponse
	asCallError      = ocppmsg.AsCallError
	decode           = ocppmsg.Decode
	call             = ocppmsg.Call
	str              = ocppmsg.Str
	integer          = ocppmsg.Int
	sub              = ocppmsg.Sub
	list             = ocppmsg.List
)

// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// An address names one point of one charging station: `<station>/<point>` for the station as a whole, or
// `<station>/<n>[.<c>]/<point>` for its connector n (OCPP 1.6) or EVSE n with its connector c (OCPP 2.x); 0 is the
// station itself. The forms are the catalog's (packages/edge-contract field-catalog.ts 'ocpp'); addressForm below is
// the same grammar, and test/address-cases.json is run through both.

// Measurands is every measurand OCPP 1.6J, 2.0.1 and 2.1 name.
var Measurands = []string{
	"Current.Export", "Current.Export.Minimum", "Current.Export.Offered", "Current.Import", "Current.Import.Minimum",
	"Current.Import.Offered", "Current.Offered", "Display.BatteryEnergyCapacity", "Display.ChargingComplete", "Display.InletHot",
	"Display.MaximumSOC", "Display.MinimumSOC", "Display.PresentSOC", "Display.RemainingTimeToMaximumSOC",
	"Display.RemainingTimeToMinimumSOC", "Display.RemainingTimeToTargetSOC", "Display.TargetSOC", "Energy.Active.Export.Interval",
	"Energy.Active.Export.Register", "Energy.Active.Import.CableLoss", "Energy.Active.Import.Interval",
	"Energy.Active.Import.LocalGeneration.Register", "Energy.Active.Import.Register", "Energy.Active.Net",
	"Energy.Active.Setpoint.Interval", "Energy.Apparent.Export", "Energy.Apparent.Import", "Energy.Apparent.Net",
	"Energy.Reactive.Export.Interval", "Energy.Reactive.Export.Register", "Energy.Reactive.Import.Interval",
	"Energy.Reactive.Import.Register", "Energy.Reactive.Net", "EnergyRequest.Bulk", "EnergyRequest.Maximum",
	"EnergyRequest.Maximum.V2X", "EnergyRequest.Minimum", "EnergyRequest.Minimum.V2X", "EnergyRequest.Target", "Frequency",
	"Power.Active.Export", "Power.Active.Import", "Power.Active.Residual", "Power.Active.Setpoint", "Power.Export.Minimum",
	"Power.Export.Offered", "Power.Factor", "Power.Import.Minimum", "Power.Import.Offered", "Power.Offered",
	"Power.Reactive.Export", "Power.Reactive.Import", "RPM", "SoC", "Temperature", "Voltage", "Voltage.Maximum", "Voltage.Minimum",
}

// Phases and Locations are the sampled value's phase and location (Outlet when a sample names none).
var (
	Phases    = []string{"L1", "L2", "L3", "N", "L1-N", "L2-N", "L3-N", "L1-L2", "L2-L3", "L3-L1"}
	Locations = []string{"Outlet", "Inlet", "Body", "Cable", "EV", "Upstream"}
)

// The station's own points.
const (
	ptConnected         = "connected"
	ptVersion           = "version"
	ptHeartbeat         = "heartbeat"
	ptBoot              = "boot"
	ptFirmwareStatus    = "firmwareStatus"
	ptDiagnosticsStatus = "diagnosticsStatus"
	ptLogStatus         = "logStatus"
	ptSecurityEvent     = "securityEvent"
	ptConfig            = "config"
	ptVariable          = "variable"
	ptLast              = "last"
	ptCall              = "call"
	ptReset             = "reset"
	ptTrigger           = "trigger"
	ptClearCache        = "clearCache"
	ptFirmware          = "firmware"
	ptDiagnostics       = "diagnostics"
	ptLocalList         = "localList"
	ptDataTransfer      = "dataTransfer"
)

// A connector's (an EVSE's) points.
const (
	ptStatus            = "status"
	ptErrorCode         = "errorCode"
	ptInfo              = "info"
	ptVendorErrorCode   = "vendorErrorCode"
	ptMeter             = "meter"
	ptTransaction       = "transaction"
	ptStart             = "start"
	ptStop              = "stop"
	ptUnlock            = "unlock"
	ptAvailability      = "availability"
	ptLimit             = "limit"
	ptClearLimit        = "clearLimit"
	ptReserve           = "reserve"
	ptCancelReservation = "cancelReservation"
)

// BootFields are the BootNotification's fields a point can read on its own (boot/<field>).
var BootFields = []string{"vendor", "model", "serialNumber", "chargeBoxSerialNumber", "firmwareVersion", "iccid", "imsi", "meterType", "meterSerialNumber", "reason"}

// TransactionFields are a connector's transaction points (transaction/<field>).
var TransactionFields = []string{"id", "active", "idTag", "start", "stop", "meterStart", "meterStop", "reason", "state"}

// AttributeTypes are a device model variable's attributes (2.x): Actual when an address names none.
var AttributeTypes = []string{"Actual", "Target", "MinSet", "MaxSet"}

func alt(xs []string) string {
	q := make([]string, len(xs))
	for i, x := range xs {
		q[i] = regexp.QuoteMeta(x)
	}
	return strings.Join(q, "|")
}

const (
	stationRe   = `[^/\s]{1,48}`
	connectorRe = `(?:0|[1-9]\d{0,3})(?:\.[1-9]\d{0,3})?`
	actionRe    = `[A-Z][A-Za-z0-9]{1,63}`
	nameRe      = `[A-Za-z0-9_-]{1,50}`
	instanceRe  = `[A-Za-z0-9_.-]{1,50}`
)

var (
	componentRe = nameRe + `(?:\.` + instanceRe + `)?(?:@[1-9]\d{0,3}(?:\.[1-9]\d{0,3})?)?`
	variableRe  = nameRe + `(?:\.` + instanceRe + `)?(?::(?:` + alt(AttributeTypes) + `))?`
	stationPt   = `(?:connected|version|heartbeat|boot(?:/(?:` + alt(BootFields) + `))?|firmwareStatus|diagnosticsStatus|logStatus|securityEvent` +
		`|config/[^/\s]{1,50}|variable/` + componentRe + `/` + variableRe + `|last/` + actionRe + `|call/` + actionRe +
		`|reset|trigger|clearCache|firmware|diagnostics|localList|dataTransfer/[^/\s]{1,255}(?:/[^/\s]{1,50})?)`
	connectorPt = `(?:status|errorCode|info|vendorErrorCode|meter/(?:` + alt(Measurands) + `)(?:/(?:` + alt(Phases) + `))?(?:@(?:` + alt(Locations) + `))?` +
		`|transaction/(?:` + alt(TransactionFields) + `)|start|stop|unlock|availability|limit/(?:A|W)|clearLimit|reserve|cancelReservation|trigger)`
	// addressForm is the whole grammar, as the catalog's pattern writes it.
	addressForm = regexp.MustCompile(`^` + stationRe + `/(?:` + stationPt + `|` + connectorRe + `/` + connectorPt + `)$`)
)

// addr is a parsed address.
type addr struct {
	station string
	// connector is the 1.6 connector or 2.x EVSE (0: the station); plug the 2.x connector within it (0: none named).
	connector, plug int
	scoped          bool // a connector's point
	point           string
	// arg is what follows the point: the boot field, config key, action, measurand, transaction field, limit unit,
	// vendor id; arg2 the data transfer's message id.
	arg, arg2 string
	// A meter point's phase and location.
	phase, location string
	// A variable point (2.x device model).
	variable *variableRef
}

type variableRef struct {
	component, componentInstance string
	evse, evseConnector          int
	name, instance, attribute    string
}

// key is the address as the cache names it.
func (a addr) key() string {
	if !a.scoped {
		if a.arg == "" {
			return a.station + "/" + a.point
		}
		return a.station + "/" + a.point + "/" + a.arg
	}
	return fmt.Sprintf("%s/%s/%s", a.station, a.where(), a.rest())
}

// where is the connector part: "1", "1.2".
func (a addr) where() string {
	if a.plug > 0 {
		return fmt.Sprintf("%d.%d", a.connector, a.plug)
	}
	return strconv.Itoa(a.connector)
}

func (a addr) rest() string {
	switch a.point {
	case ptMeter:
		s := ptMeter + "/" + a.arg
		if a.phase != "" {
			s += "/" + a.phase
		}
		if a.location != "" && a.location != "Outlet" {
			s += "@" + a.location
		}
		return s
	case ptTransaction, ptLimit:
		return a.point + "/" + a.arg
	}
	return a.point
}

// parse reads an address, or says why it is not one.
func parse(address string) (addr, error) {
	s := strings.TrimSpace(address)
	if !addressForm.MatchString(s) {
		return addr{}, fmt.Errorf("%q is not an OCPP point: <station>/<point> or <station>/<connector>/<point>, e.g. CP001/1/status, CP001/1/meter/Energy.Active.Import.Register, CP001/heartbeat", address)
	}
	station, rest, _ := strings.Cut(s, "/")
	a := addr{station: station}
	first, tail, _ := strings.Cut(rest, "/")
	if c, p, ok := connectorOf(first); ok && tail != "" {
		a.scoped, a.connector, a.plug = true, c, p
		point, arg, _ := strings.Cut(tail, "/")
		a.point = point
		switch point {
		case ptMeter:
			if at := strings.LastIndexByte(arg, '@'); at >= 0 {
				a.location, arg = arg[at+1:], arg[:at]
			}
			a.arg, a.phase, _ = strings.Cut(arg, "/")
		case ptTransaction, ptLimit:
			a.arg = arg
		}
		return a, nil
	}
	a.point, a.arg, _ = strings.Cut(rest, "/")
	switch a.point {
	case ptVariable:
		comp, v, _ := strings.Cut(a.arg, "/")
		a.variable = variableOf(comp, v)
	case ptDataTransfer:
		a.arg, a.arg2, _ = strings.Cut(a.arg, "/")
	}
	return a, nil
}

// connectorOf reads "1" or "1.2".
func connectorOf(s string) (connector, plug int, ok bool) {
	c, p, dotted := strings.Cut(s, ".")
	n, err := strconv.Atoi(c)
	if err != nil || n < 0 || (c != "0" && strings.HasPrefix(c, "0")) {
		return 0, 0, false
	}
	if !dotted {
		return n, 0, true
	}
	m, err := strconv.Atoi(p)
	if err != nil || m < 1 {
		return 0, 0, false
	}
	return n, m, true
}

func variableOf(comp, v string) *variableRef {
	r := &variableRef{attribute: "Actual"}
	if c, at, ok := strings.Cut(comp, "@"); ok {
		comp = c
		r.evse, r.evseConnector, _ = connectorOf(at)
	}
	r.component, r.componentInstance, _ = strings.Cut(comp, ".")
	if n, attr, ok := strings.Cut(v, ":"); ok {
		v, r.attribute = n, attr
	}
	r.name, r.instance, _ = strings.Cut(v, ".")
	return r
}

// variableKey names a device model variable as NotifyReport and NotifyEvent name it, for the cache.
func variableKey(component, componentInstance string, evse, connector int, name, instance, attribute string) string {
	c := component
	if componentInstance != "" {
		c += "." + componentInstance
	}
	if evse > 0 {
		c += "@" + strconv.Itoa(evse)
		if connector > 0 {
			c += "." + strconv.Itoa(connector)
		}
	}
	v := name
	if instance != "" {
		v += "." + instance
	}
	if attribute == "" {
		attribute = "Actual"
	}
	return c + "/" + v + ":" + attribute
}

func (r *variableRef) key() string {
	return variableKey(r.component, r.componentInstance, r.evse, r.evseConnector, r.name, r.instance, r.attribute)
}

// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	ocpp "github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/server"
)

// A station is one charging station as the central system knows it: its session while connected, and the last value
// of each of its points, by the point's key relative to the station ("heartbeat", "1/status", "1/meter/Voltage/L1").
// Its values stay while it is away (they read as not connected) and are there again when it comes back.
type station struct {
	ep *endpoint
	id string

	mu      sync.Mutex
	session *server.Session
	values  map[string]value
	// listeners are told each changed key (subscriptions).
	listeners map[int]func(key string)
	nextL     int
	// tx is each connector's open transaction id; txConnector the connector of each transaction id.
	tx          map[int]string
	txConnector map[string]int
	// limitAsked is when each charging limit point was last asked of the station before it was known.
	limitAsked  map[string]time.Time
	reservation map[int]int
	// heard: the station has sent a message in its session now.
	heard      bool
	actions    map[string]bool // the actions the station has sent (browse)
	connectors map[string]bool // the connectors (and EVSE connectors) it has named, as "1", "1.2"
}

func newStation(ep *endpoint, id string) *station {
	return &station{ep: ep, id: id, values: map[string]value{}, listeners: map[int]func(string){}, tx: map[int]string{},
		txConnector: map[string]int{}, reservation: map[int]int{}, actions: map[string]bool{}, connectors: map[string]bool{}}
}

func (st *station) peer() *server.Session {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.session
}

func (st *station) attach(s *server.Session) {
	st.mu.Lock()
	st.session, st.heard = s, false
	st.mu.Unlock()
	st.set(ptConnected, true)
	st.set(ptVersion, s.Version().String())
}

// detach ends the station's session if it is still this one; true when it did.
func (st *station) detach(s *server.Session, _ error) bool {
	st.mu.Lock()
	if st.session != s {
		st.mu.Unlock()
		return false
	}
	st.session = nil
	st.mu.Unlock()
	st.set(ptConnected, false)
	return true
}

func (st *station) set(key string, v any) { st.setAt(key, v, time.Now()) }

func (st *station) setAt(key string, v any, at time.Time) {
	st.mu.Lock()
	st.values[key] = value{v: v, at: at}
	st.mu.Unlock()
	st.notify(key)
}

func (st *station) notify(key string) {
	st.mu.Lock()
	ls := make([]func(string), 0, len(st.listeners))
	for _, l := range st.listeners {
		ls = append(ls, l)
	}
	st.mu.Unlock()
	for _, l := range ls {
		l(key)
	}
}

// del forgets values (a key the station does not have, a limit cleared): they read bad.
func (st *station) del(keys ...string) {
	st.mu.Lock()
	for _, k := range keys {
		delete(st.values, k)
	}
	st.mu.Unlock()
	for _, k := range keys {
		st.notify(k)
	}
}

func (st *station) get(key string) (value, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.values[key]
	return v, ok
}

func (st *station) listen(f func(key string)) func() {
	st.mu.Lock()
	id := st.nextL
	st.nextL++
	st.listeners[id] = f
	st.mu.Unlock()
	return func() {
		st.mu.Lock()
		delete(st.listeners, id)
		st.mu.Unlock()
	}
}

func (st *station) keys(prefix string) []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []string
	for k := range st.values {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

func (st *station) saw(connector string) {
	st.mu.Lock()
	st.connectors[connector] = true
	st.mu.Unlock()
}

// dispatcher answers the stations' CALLs and takes their SENDs, for every version.
type dispatcher struct{ ep *endpoint }

func (d *dispatcher) Dispatch(ctx context.Context, p ocpp.Peer, name string, payload json.RawMessage) (json.RawMessage, error) {
	v := p.Version()
	if !sentBy(v, ocpp.ChargingStation, name) {
		return nil, ocpp.NewCallError(ocpp.NotImplemented, name+" is not an action a charging station sends")
	}
	if err := validateRequest(v, name, payload); err != nil {
		return nil, asCallError(err)
	}
	req, err := decode(payload)
	if err != nil {
		return nil, ocpp.NewCallError(ocpp.FormatViolation, err.Error())
	}
	st := d.ep.station(p.ID())
	st.took(name, req)
	resp := st.answer(v, name, req)
	raw, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	if err := validateResponse(v, name, raw); err != nil {
		return nil, ocpp.NewCallError(ocpp.InternalError, "")
	}
	return raw, nil
}

// DispatchSend takes an OCPP 2.1 SEND (NotifyPeriodicEventStream): kept as the station's last message of its action.
func (d *dispatcher) DispatchSend(_ context.Context, p ocpp.Peer, name string, payload json.RawMessage) error {
	if err := validateRequest(p.Version(), name, payload); err != nil {
		return err
	}
	req, err := decode(payload)
	if err != nil {
		return err
	}
	d.ep.station(p.ID()).took(name, req)
	return nil
}

// took keeps a station's message as its action's last one (last/<Action>).
func (st *station) took(name string, req doc) {
	st.mu.Lock()
	st.actions[name] = true
	first := !st.heard
	st.heard = true
	session := st.session
	st.mu.Unlock()
	st.set(ptLast+"/"+name, req)
	if !first {
		return
	}
	st.ep.talking()
	// A station that connects again without booting (the gateway restarted, its network came back) is asked for its
	// BootNotification, so its boot points read again.
	if _, booted := st.get(ptBoot); !booted && name != "BootNotification" && session != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), st.ep.cfg.timeout())
			defer cancel()
			_, _ = call(ctx, session, ocpp.CSMS, "TriggerMessage", doc{"requestedMessage": "BootNotification"})
		}()
	}
}

// talking says whether the station has sent a message in its session now.
func (st *station) talking() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.session != nil && st.heard
}

// answer is the central system's answer to a station's CALL, after taking what it says.
func (st *station) answer(v ocpp.Version, name string, req doc) doc {
	now := time.Now().UTC()
	nowText := now.Format(time.RFC3339)
	switch name {
	case "BootNotification":
		st.boot(v, req)
		return doc{"status": "Accepted", "currentTime": nowText, "interval": st.ep.cfg.HeartbeatS}
	case "Heartbeat":
		st.set(ptHeartbeat, now)
		return doc{"currentTime": nowText}
	case "StatusNotification":
		st.status(v, req, now)
	case "MeterValues":
		n := connectorField(v, req)
		st.samples(v, strconv.Itoa(n), list(req, "meterValue"))
	case "Authorize":
		if v == ocpp.V16 {
			return doc{"idTagInfo": st.idTagInfo(str(req, "idTag"))}
		}
		return doc{"idTokenInfo": st.idTokenInfo(sub(req, "idToken"))}
	case "StartTransaction":
		return st.startTransaction(req)
	case "StopTransaction":
		return st.stopTransaction(req)
	case "TransactionEvent":
		return st.transactionEvent(req)
	case "FirmwareStatusNotification", "SignedFirmwareStatusNotification":
		st.set(ptFirmwareStatus, str(req, "status"))
	case "DiagnosticsStatusNotification":
		st.set(ptDiagnosticsStatus, str(req, "status"))
	case "LogStatusNotification":
		st.set(ptLogStatus, str(req, "status"))
	case "SecurityEventNotification":
		st.set(ptSecurityEvent, str(req, "type"))
	case "NotifyReport":
		st.report(req)
	case "NotifyEvent":
		st.events(req)
	case "DataTransfer":
		return doc{"status": "UnknownVendorId"}
	case "SignCertificate":
		// The gateway is no certificate authority: it signs no station's certificate.
		return doc{"status": "Rejected"}
	case "Get15118EVCertificate":
		return doc{"status": "Failed", "exiResponse": ""}
	case "GetCertificateStatus":
		return doc{"status": "Failed"}
	case "GetCertificateChainStatus":
		// The gateway checks no certificate's revocation: each one asked about is answered Failed.
		var out []any
		for _, r := range list(req, "certificateStatusRequests") {
			out = append(out, doc{"certificateHashData": r["certificateHashData"], "source": str(r, "source"), "status": "Failed", "nextUpdate": nowText})
		}
		return doc{"certificateStatus": out}
	case "NotifyEVChargingNeeds":
		// The gateway computes no charging schedule for an EV.
		return doc{"status": "Rejected"}
	case "NotifyEVChargingSchedule", "OpenPeriodicEventStream":
		return doc{"status": "Accepted"}
	case "PullDynamicScheduleUpdate":
		return doc{"status": "Rejected"}
	case "VatNumberValidation":
		return doc{"vatNumber": str(req, "vatNumber"), "status": "Rejected"}
	}
	return doc{}
}

// connectorField is a message's connector (1.6 connectorId) or EVSE (2.x evseId).
func connectorField(v ocpp.Version, req doc) int {
	k := "evseId"
	if v == ocpp.V16 {
		k = "connectorId"
	}
	n, _ := integer(req, k)
	return n
}

func (st *station) boot(v ocpp.Version, req doc) {
	f := map[string]string{}
	if v == ocpp.V16 {
		f["vendor"], f["model"] = str(req, "chargePointVendor"), str(req, "chargePointModel")
		f["serialNumber"], f["chargeBoxSerialNumber"] = str(req, "chargePointSerialNumber"), str(req, "chargeBoxSerialNumber")
		f["firmwareVersion"], f["iccid"], f["imsi"] = str(req, "firmwareVersion"), str(req, "iccid"), str(req, "imsi")
		f["meterType"], f["meterSerialNumber"] = str(req, "meterType"), str(req, "meterSerialNumber")
	} else {
		cs := sub(req, "chargingStation")
		modem := sub(cs, "modem")
		f["vendor"], f["model"], f["serialNumber"] = str(cs, "vendorName"), str(cs, "model"), str(cs, "serialNumber")
		f["firmwareVersion"], f["iccid"], f["imsi"] = str(cs, "firmwareVersion"), str(modem, "iccid"), str(modem, "imsi")
		f["reason"] = str(req, "reason")
	}
	for k, x := range f {
		if x != "" {
			st.set(ptBoot+"/"+k, x)
		}
	}
	st.set(ptBoot, req)
}

func (st *station) status(v ocpp.Version, req doc, now time.Time) {
	at := timeOf(str(req, "timestamp"), now)
	if v == ocpp.V16 {
		n, _ := integer(req, "connectorId")
		c := strconv.Itoa(n)
		st.saw(c)
		st.setAt(c+"/"+ptStatus, str(req, "status"), at)
		st.setAt(c+"/"+ptErrorCode, str(req, "errorCode"), at)
		st.setAt(c+"/"+ptInfo, str(req, "info"), at)
		st.setAt(c+"/"+ptVendorErrorCode, str(req, "vendorErrorCode"), at)
		return
	}
	e, _ := integer(req, "evseId")
	c, _ := integer(req, "connectorId")
	where := strconv.Itoa(e) + "." + strconv.Itoa(c)
	st.saw(strconv.Itoa(e))
	st.saw(where)
	st.setAt(where+"/"+ptStatus, str(req, "connectorStatus"), at)
	// An EVSE's status is that of its connector that last reported.
	st.setAt(strconv.Itoa(e)+"/"+ptStatus, str(req, "connectorStatus"), at)
}

func timeOf(s string, fallback time.Time) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return fallback
}

// samples takes meter values: each sampled value as meter/<measurand>[/<phase>][@<location>] of the connector, in its
// unit's base unit.
func (st *station) samples(v ocpp.Version, connector string, mvs []doc) {
	st.saw(connector)
	for _, mv := range mvs {
		at := timeOf(str(mv, "timestamp"), time.Now())
		for _, s := range list(mv, "sampledValue") {
			if str(s, "format") == "SignedData" {
				continue // a signed reading carries no number
			}
			f, err := strconv.ParseFloat(str(s, "value"), 64)
			if err != nil {
				continue
			}
			unit, multiplier := str(s, "unit"), 0
			if v != ocpp.V16 {
				u := sub(s, "unitOfMeasure")
				unit = str(u, "unit")
				multiplier, _ = integer(u, "multiplier")
			}
			f, _ = scaled(f, unit, multiplier)
			measurand := str(s, "measurand")
			if measurand == "" {
				measurand = "Energy.Active.Import.Register"
			}
			key := connector + "/" + ptMeter + "/" + measurand
			if p := str(s, "phase"); p != "" {
				key += "/" + p
			}
			if l := str(s, "location"); l != "" && l != "Outlet" {
				key += "@" + l
			}
			st.setAt(key, f, at)
		}
	}
}

// idTagInfo answers a 1.6 idTag by the authorization setting.
func (st *station) idTagInfo(idTag string) doc {
	if st.ep.cfg.accepts(idTag) {
		return doc{"status": "Accepted"}
	}
	return doc{"status": "Invalid"}
}

// idTokenInfo answers a 2.x idToken by the authorization setting (a token with nothing to check is accepted).
func (st *station) idTokenInfo(tok doc) doc {
	id := str(tok, "idToken")
	if id == "" || str(tok, "type") == "NoAuthorization" || st.ep.cfg.accepts(id) {
		return doc{"status": "Accepted"}
	}
	return doc{"status": "Invalid"}
}

func (st *station) startTransaction(req doc) doc {
	n, _ := integer(req, "connectorId")
	c := strconv.Itoa(n)
	info := st.idTagInfo(str(req, "idTag"))
	id := strconv.FormatInt(st.ep.nextTransaction(), 10)
	at := timeOf(str(req, "timestamp"), time.Now())
	st.mu.Lock()
	st.tx[n], st.txConnector[id] = id, n
	st.mu.Unlock()
	st.saw(c)
	st.setAt(c+"/transaction/id", id, at)
	st.setAt(c+"/transaction/active", info["status"] == "Accepted", at)
	st.setAt(c+"/transaction/idTag", str(req, "idTag"), at)
	st.setAt(c+"/transaction/start", at, at)
	if f, err := strconv.ParseFloat(str(req, "meterStart"), 64); err == nil {
		st.setAt(c+"/transaction/meterStart", f, at)
	}
	n64, _ := strconv.ParseInt(id, 10, 64)
	return doc{"idTagInfo": info, "transactionId": n64}
}

func (st *station) stopTransaction(req doc) doc {
	id := str(req, "transactionId")
	at := timeOf(str(req, "timestamp"), time.Now())
	st.mu.Lock()
	n, ok := st.txConnector[id]
	if ok && st.tx[n] == id {
		delete(st.tx, n)
	}
	delete(st.txConnector, id)
	st.mu.Unlock()
	if ok {
		c := strconv.Itoa(n)
		st.setAt(c+"/transaction/active", false, at)
		st.setAt(c+"/transaction/stop", at, at)
		st.setAt(c+"/transaction/reason", orText(str(req, "reason"), "Local"), at)
		if f, err := strconv.ParseFloat(str(req, "meterStop"), 64); err == nil {
			st.setAt(c+"/transaction/meterStop", f, at)
		}
		st.samples(ocpp.V16, c, list(req, "transactionData"))
	}
	if t := str(req, "idTag"); t != "" {
		return doc{"idTagInfo": st.idTagInfo(t)}
	}
	return doc{}
}

func orText(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// transactionEvent takes a 2.x transaction's start, updates and end.
func (st *station) transactionEvent(req doc) doc {
	info := sub(req, "transactionInfo")
	id := str(info, "transactionId")
	at := timeOf(str(req, "timestamp"), time.Now())
	st.mu.Lock()
	n, known := st.txConnector[id]
	if e, ok := integer(sub(req, "evse"), "id"); ok {
		n, known = e, true
	}
	if known {
		st.txConnector[id] = n
		if str(req, "eventType") == "Ended" {
			delete(st.tx, n)
			delete(st.txConnector, id)
		} else {
			st.tx[n] = id
		}
	}
	st.mu.Unlock()
	out := doc{}
	tok := sub(req, "idToken")
	if tok != nil {
		out["idTokenInfo"] = st.idTokenInfo(tok)
	}
	if !known {
		return out
	}
	c := strconv.Itoa(n)
	st.saw(c)
	st.setAt(c+"/transaction/id", id, at)
	switch str(req, "eventType") {
	case "Started":
		st.setAt(c+"/transaction/active", true, at)
		st.setAt(c+"/transaction/start", at, at)
		if e, ok := energyOf(list(req, "meterValue")); ok {
			st.setAt(c+"/transaction/meterStart", e, at)
		}
	case "Ended":
		st.setAt(c+"/transaction/active", false, at)
		st.setAt(c+"/transaction/stop", at, at)
		st.setAt(c+"/transaction/reason", orText(str(info, "stoppedReason"), "Local"), at)
		if e, ok := energyOf(list(req, "meterValue")); ok {
			st.setAt(c+"/transaction/meterStop", e, at)
		}
	}
	if tok != nil {
		st.setAt(c+"/transaction/idTag", str(tok, "idToken"), at)
	}
	if s := str(info, "chargingState"); s != "" {
		st.setAt(c+"/transaction/state", s, at)
	}
	st.samples(ocpp.V201, c, list(req, "meterValue"))
	return out
}

// energyOf is the energy register a 2.x transaction event carries, in Wh.
func energyOf(mvs []doc) (float64, bool) {
	for _, mv := range mvs {
		for _, s := range list(mv, "sampledValue") {
			if m := str(s, "measurand"); (m == "" || m == "Energy.Active.Import.Register") && str(s, "phase") == "" {
				f, err := strconv.ParseFloat(str(s, "value"), 64)
				if err != nil {
					continue
				}
				u := sub(s, "unitOfMeasure")
				mult, _ := integer(u, "multiplier")
				f, _ = scaled(f, str(u, "unit"), mult)
				return f, true
			}
		}
	}
	return 0, false
}

// report takes a 2.x NotifyReport: each attribute's value as its variable point, and the part to the browse that
// asked for it.
func (st *station) report(req doc) {
	rid, _ := integer(req, "requestId")
	st.ep.report(rid, req)
	for _, rd := range list(req, "reportData") {
		comp, vr := sub(rd, "component"), sub(rd, "variable")
		evse := sub(comp, "evse")
		e, _ := integer(evse, "id")
		c, _ := integer(evse, "connectorId")
		for _, a := range list(rd, "variableAttribute") {
			if _, ok := a["value"]; !ok {
				continue
			}
			key := variableKey(str(comp, "name"), str(comp, "instance"), e, c, str(vr, "name"), str(vr, "instance"), str(a, "type"))
			st.set(ptVariable+"/"+key, str(a, "value"))
		}
	}
}

// events takes a 2.x NotifyEvent: each event's actual value as its variable's.
func (st *station) events(req doc) {
	for _, ev := range list(req, "eventData") {
		comp, vr := sub(ev, "component"), sub(ev, "variable")
		evse := sub(comp, "evse")
		e, _ := integer(evse, "id")
		c, _ := integer(evse, "connectorId")
		key := variableKey(str(comp, "name"), str(comp, "instance"), e, c, str(vr, "name"), str(vr, "instance"), "Actual")
		st.setAt(ptVariable+"/"+key, str(ev, "actualValue"), timeOf(str(ev, "timestamp"), time.Now()))
	}
}

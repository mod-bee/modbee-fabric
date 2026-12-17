// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
	ocpp "github.com/otfabric/go-ocpp"
)

// Writes are the central system's requests to a station. A configuration key or device model variable is set and
// read back; a charging limit reads as the limit the station accepted; every other point is a command, and reads as
// the station's answer to it: its status ("Accepted", "Rejected", "Unlocked"…), or the whole answer for a json point.

var requestSeq atomic.Int64

func init() { requestSeq.Store(time.Now().Unix() % 1_000_000) }

// nextRequest numbers a request the station answers later by it (a report, a log upload, a firmware update).
func nextRequest() int { return int(requestSeq.Add(1)) }

func (c *conn) Write(ctx context.Context, items []*pb.WriteItem) ([]*pb.WriteStatus, error) {
	out := make([]*pb.WriteStatus, len(items))
	for i, wi := range items {
		out[i] = c.write(ctx, wi)
	}
	return out, nil
}

func (c *conn) write(ctx context.Context, wi *pb.WriteItem) *pb.WriteStatus {
	it := wi.GetItem()
	ws := &pb.WriteStatus{ItemId: it.GetItemId()}
	fail := func(err error) *pb.WriteStatus { ws.Error = err.Error(); return ws }
	a, err := parse(it.GetAddress())
	if err != nil {
		return fail(err)
	}
	st := c.ep.known(a.station)
	s := (*stationSession)(nil)
	if st != nil {
		if p := st.peer(); p != nil {
			s = &stationSession{st: st, p: p}
		}
	}
	if s == nil {
		return fail(fmt.Errorf("charging station %s is not connected", a.station))
	}
	v, err := written(wi)
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(ctx, c.ep.cfg.timeout())
	defer cancel()
	key, result, err := s.command(ctx, a, v)
	if err != nil {
		return fail(err)
	}
	if key != "" {
		st.set(key, result)
	}
	if !a.scoped && (a.point == ptConfig || a.point == ptVariable) {
		vals := make([]*pb.Value, 1)
		st.readDevice(ctx, []*pb.Item{it}, []int{0}, vals)
		ws.ReadBack = vals[0]
		ws.Ok = vals[0].GetQuality() == drv.QualityGood
		if !ws.Ok {
			ws.Error = "written, but the station's value could not be read back"
		}
		return ws
	}
	ws.Ok, ws.ReadBack = true, st.read(it, a)
	return ws
}

// stationSession is a connected station, for one request.
type stationSession struct {
	st *station
	p  ocpp.Peer
}

func (s *stationSession) v16() bool { return s.p.Version() == ocpp.V16 }

func (s *stationSession) call(ctx context.Context, name string, payload any) (doc, error) {
	return call(ctx, s.p, ocpp.CSMS, name, payload)
}

// accepted is a command's answer, or why the station refused it.
func accepted(resp doc, ok ...string) (doc, error) {
	st := str(resp, "status")
	if st == "" {
		return resp, nil
	}
	for _, o := range append(ok, "Accepted") {
		if st == o {
			return resp, nil
		}
	}
	why := st
	if info := sub(resp, "statusInfo"); info != nil {
		why += ": " + str(info, "reasonCode")
		if t := str(info, "additionalInfo"); t != "" {
			why += " (" + t + ")"
		}
	}
	return resp, fmt.Errorf("the station answered %s", why)
}

// command sends what a point's write asks; it returns the key to keep the result under and the result.
func (s *stationSession) command(ctx context.Context, a addr, v any) (string, any, error) {
	if a.scoped {
		return s.connectorCommand(ctx, a, v)
	}
	key := cacheKey(a)
	var resp doc
	var err error
	switch a.point {
	case ptConfig:
		if !s.v16() {
			return "", nil, errors.New("configuration keys are OCPP 1.6: a 2.x station's settings are variable/<component>/<variable> points")
		}
		resp, err = s.call(ctx, "ChangeConfiguration", doc{"key": a.arg, "value": text(v)})
		if err == nil {
			_, err = accepted(resp, "RebootRequired")
		}
		return "", nil, err
	case ptVariable:
		if s.v16() {
			return "", nil, errors.New("device model variables are OCPP 2.x: a 1.6 station's settings are config/<key> points")
		}
		r := a.variable
		resp, err = s.call(ctx, "SetVariables", doc{"setVariableData": []any{doc{
			"attributeType": r.attribute, "attributeValue": text(v), "component": componentDoc(r), "variable": variableDoc(r)}}})
		if err == nil {
			for _, res := range list(resp, "setVariableResult") {
				if st := str(res, "attributeStatus"); st != "Accepted" && st != "RebootRequired" {
					err = fmt.Errorf("the station answered %s", st)
				}
			}
		}
		return "", nil, err
	case ptCall:
		payload, perr := asObject(v)
		if perr != nil {
			return "", nil, perr
		}
		resp, err = s.call(ctx, a.arg, payload)
		if err != nil {
			return "", nil, err
		}
		return key, resp, nil
	case ptReset:
		kind := text(v)
		if _, ok := v.(bool); ok || kind == "" {
			kind = map[bool]string{true: "Soft", false: "OnIdle"}[s.v16()] // the gentle reset
		}
		resp, err = s.call(ctx, "Reset", doc{"type": kind})
	case ptTrigger:
		resp, err = s.trigger(ctx, text(v), 0)
	case ptClearCache:
		resp, err = s.call(ctx, "ClearCache", doc{})
	case ptFirmware:
		now := time.Now().UTC().Format(time.RFC3339)
		if s.v16() {
			resp, err = s.call(ctx, "UpdateFirmware", doc{"location": text(v), "retrieveDate": now})
		} else {
			resp, err = s.call(ctx, "UpdateFirmware", doc{"requestId": nextRequest(), "firmware": doc{"location": text(v), "retrieveDateTime": now}})
		}
	case ptDiagnostics:
		if s.v16() {
			resp, err = s.call(ctx, "GetDiagnostics", doc{"location": text(v)})
		} else {
			resp, err = s.call(ctx, "GetLog", doc{"logType": "DiagnosticsLog", "requestId": nextRequest(), "log": doc{"remoteLocation": text(v)}})
		}
	case ptLocalList:
		resp, err = s.sendLocalList(ctx, v)
	case ptDataTransfer:
		req := doc{"vendorId": a.arg}
		if a.arg2 != "" {
			req["messageId"] = a.arg2
		}
		if v != nil && text(v) != "" {
			req["data"] = text(v)
		}
		resp, err = s.call(ctx, "DataTransfer", req)
	default:
		return "", nil, fmt.Errorf("%s is read only: it is what the station reports", a.point)
	}
	if err != nil {
		return "", nil, err
	}
	if _, err := accepted(resp, okStatuses...); err != nil {
		return key, str(resp, "status"), err
	}
	return key, answerValue(resp), nil
}

// okStatuses are the answers that say a command was carried out, beside Accepted.
var okStatuses = []string{"Unlocked", "Scheduled", "AcceptedCanceled", "RebootRequired"}

func asObject(v any) (doc, error) {
	switch x := v.(type) {
	case map[string]any:
		return x, nil
	case string:
		var d doc
		if err := json.Unmarshal([]byte(x), &d); err != nil {
			return nil, fmt.Errorf("a call's request is a JSON object: %w", err)
		}
		return d, nil
	case nil:
		return doc{}, nil
	}
	return nil, fmt.Errorf("a call's request is a JSON object, not %T", v)
}

func componentDoc(r *variableRef) doc {
	d := doc{"name": r.component}
	if r.componentInstance != "" {
		d["instance"] = r.componentInstance
	}
	if r.evse > 0 {
		e := doc{"id": r.evse}
		if r.evseConnector > 0 {
			e["connectorId"] = r.evseConnector
		}
		d["evse"] = e
	}
	return d
}

func variableDoc(r *variableRef) doc {
	d := doc{"name": r.name}
	if r.instance != "" {
		d["instance"] = r.instance
	}
	return d
}

func (s *stationSession) trigger(ctx context.Context, message string, connector int) (doc, error) {
	if s.v16() {
		req := doc{"requestedMessage": message}
		if connector > 0 {
			req["connectorId"] = connector
		}
		return s.call(ctx, "TriggerMessage", req)
	}
	req := doc{"requestedMessage": message}
	if connector > 0 {
		req["evse"] = doc{"id": connector}
	}
	return s.call(ctx, "TriggerMessage", req)
}

// sendLocalList replaces the station's local authorization list with the tokens written: a JSON list of tokens (an
// object each in the version's own shape, or a token's text), or the tokens as text separated by commas.
func (s *stationSession) sendLocalList(ctx context.Context, v any) (doc, error) {
	var entries []any
	switch x := v.(type) {
	case []any:
		entries = x
	case string:
		var parsed []any
		if err := json.Unmarshal([]byte(x), &parsed); err == nil {
			entries = parsed
		} else {
			for _, w := range words(x) {
				entries = append(entries, w)
			}
		}
	default:
		return nil, fmt.Errorf("a local list is a list of tokens, not %T", v)
	}
	verResp, err := s.call(ctx, "GetLocalListVersion", doc{})
	if err != nil {
		return nil, err
	}
	verKey := "versionNumber"
	if s.v16() {
		verKey = "listVersion"
	}
	ver, _ := integer(verResp, verKey)
	if ver < 0 {
		ver = 0
	}
	list := make([]any, 0, len(entries))
	for _, e := range entries {
		if m, ok := e.(map[string]any); ok {
			list = append(list, m)
			continue
		}
		if s.v16() {
			list = append(list, doc{"idTag": text(e), "idTagInfo": doc{"status": "Accepted"}})
		} else {
			list = append(list, doc{"idToken": doc{"idToken": text(e), "type": "ISO14443"}, "idTokenInfo": doc{"status": "Accepted"}})
		}
	}
	if s.v16() {
		return s.call(ctx, "SendLocalList", doc{"listVersion": ver + 1, "updateType": "Full", "localAuthorizationList": list})
	}
	return s.call(ctx, "SendLocalList", doc{"versionNumber": ver + 1, "updateType": "Full", "localAuthorizationList": list})
}

// profileID is the charging profile the gateway sets on a connector: one per connector, replaced by each new limit.
func profileID(connector int) int { return 1000 + connector }

func (s *stationSession) connectorCommand(ctx context.Context, a addr, v any) (string, any, error) {
	n, key := a.connector, cacheKey(a)
	var resp doc
	var err error
	switch a.point {
	case ptStart:
		tok := text(v)
		if s.v16() {
			req := doc{"idTag": tok}
			if n > 0 {
				req["connectorId"] = n
			}
			resp, err = s.call(ctx, "RemoteStartTransaction", req)
		} else {
			req := doc{"remoteStartId": nextRequest(), "idToken": doc{"idToken": tok, "type": "Central"}}
			if n > 0 {
				req["evseId"] = n
			}
			resp, err = s.call(ctx, "RequestStartTransaction", req)
		}
	case ptStop:
		s.st.mu.Lock()
		tx, ok := s.st.tx[n]
		s.st.mu.Unlock()
		if !ok {
			return "", nil, fmt.Errorf("there is no transaction on connector %d", n)
		}
		if s.v16() {
			id, _ := strconv.ParseInt(tx, 10, 64)
			resp, err = s.call(ctx, "RemoteStopTransaction", doc{"transactionId": id})
		} else {
			resp, err = s.call(ctx, "RequestStopTransaction", doc{"transactionId": tx})
		}
	case ptUnlock:
		if s.v16() {
			resp, err = s.call(ctx, "UnlockConnector", doc{"connectorId": n})
		} else {
			resp, err = s.call(ctx, "UnlockConnector", doc{"evseId": n, "connectorId": max(a.plug, 1)})
		}
	case ptAvailability:
		kind := text(v)
		if b, ok := v.(bool); ok {
			kind = map[bool]string{true: "Operative", false: "Inoperative"}[b]
		}
		if s.v16() {
			resp, err = s.call(ctx, "ChangeAvailability", doc{"connectorId": n, "type": kind})
		} else {
			req := doc{"operationalStatus": kind}
			if n > 0 {
				e := doc{"id": n}
				if a.plug > 0 {
					e["connectorId"] = a.plug
				}
				req["evse"] = e
			}
			resp, err = s.call(ctx, "ChangeAvailability", req)
		}
	case ptLimit:
		limit, nerr := number(v)
		if nerr != nil {
			return "", nil, nerr
		}
		resp, err = s.setLimit(ctx, n, a.arg, limit)
		if err == nil {
			if _, err = accepted(resp); err == nil {
				return key, limit, nil
			}
		}
		return "", nil, err
	case ptClearLimit:
		req := doc{"chargingProfileId": profileID(n)}
		if s.v16() {
			req = doc{"id": profileID(n)}
		}
		resp, err = s.call(ctx, "ClearChargingProfile", req)
		if err == nil {
			_, err = accepted(resp, "Unknown")
			s.st.del(strconv.Itoa(n)+"/limit/A", strconv.Itoa(n)+"/limit/W")
		}
	case ptReserve:
		id := nextRequest()
		expiry := time.Now().Add(time.Duration(s.st.ep.cfg.ReservationMinutes) * time.Minute).UTC().Format(time.RFC3339)
		if s.v16() {
			resp, err = s.call(ctx, "ReserveNow", doc{"connectorId": n, "expiryDate": expiry, "idTag": text(v), "reservationId": id})
		} else {
			req := doc{"id": id, "expiryDateTime": expiry, "idToken": doc{"idToken": text(v), "type": "Central"}}
			if n > 0 {
				req["evseId"] = n
			}
			resp, err = s.call(ctx, "ReserveNow", req)
		}
		if err == nil && str(resp, "status") == "Accepted" {
			s.st.mu.Lock()
			s.st.reservation[n] = id
			s.st.mu.Unlock()
		}
	case ptCancelReservation:
		s.st.mu.Lock()
		id, ok := s.st.reservation[n]
		s.st.mu.Unlock()
		if !ok {
			return "", nil, fmt.Errorf("the gateway has made no reservation on connector %d", n)
		}
		resp, err = s.call(ctx, "CancelReservation", doc{"reservationId": id})
	case ptTrigger:
		resp, err = s.trigger(ctx, text(v), n)
	default:
		return "", nil, fmt.Errorf("%s is read only: it is what the station reports", a.point)
	}
	if err != nil {
		return "", nil, err
	}
	if _, err := accepted(resp, okStatuses...); err != nil {
		return key, str(resp, "status"), err
	}
	return key, answerValue(resp), nil
}

// answerValue is what a command point reads after it ran: the answer's status, or the answer itself when it has none.
func answerValue(resp doc) any {
	if st := str(resp, "status"); st != "" {
		return st
	}
	return resp
}

// setLimit sets the connector's charging limit (0: the station as a whole) as an absolute profile from now: for the
// station, its maximum profile; for a connector, its default for every transaction.
func (s *stationSession) setLimit(ctx context.Context, n int, unit string, limit float64) (doc, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	period := []any{doc{"startPeriod": 0, "limit": limit}}
	if s.v16() {
		purpose := "TxDefaultProfile"
		if n == 0 {
			purpose = "ChargePointMaxProfile"
		}
		return s.call(ctx, "SetChargingProfile", doc{"connectorId": n, "csChargingProfiles": doc{
			"chargingProfileId": profileID(n), "stackLevel": 0, "chargingProfilePurpose": purpose, "chargingProfileKind": "Absolute",
			"chargingSchedule": doc{"startSchedule": now, "chargingRateUnit": unit, "chargingSchedulePeriod": period}}})
	}
	purpose := "TxDefaultProfile"
	if n == 0 {
		purpose = "ChargingStationMaxProfile"
	}
	return s.call(ctx, "SetChargingProfile", doc{"evseId": n, "chargingProfile": doc{
		"id": profileID(n), "stackLevel": 0, "chargingProfilePurpose": purpose, "chargingProfileKind": "Absolute",
		"chargingSchedule": []any{doc{"id": profileID(n), "startSchedule": now, "chargingRateUnit": unit, "chargingSchedulePeriod": period}}}})
}

// currentLimit is the limit a connector (0: the station) charges at now, in a unit (A or W): the first period of the
// station's composite schedule. ok is false when the station has no schedule to say or did not answer.
func (s *stationSession) currentLimit(ctx context.Context, n int, unit string) (float64, bool) {
	req := doc{"duration": 60, "chargingRateUnit": unit}
	key := "schedule"
	if s.v16() {
		req["connectorId"], key = n, "chargingSchedule"
	} else {
		req["evseId"] = n
	}
	resp, err := s.call(ctx, "GetCompositeSchedule", req)
	if err != nil || str(resp, "status") != "Accepted" {
		return 0, false
	}
	periods := list(sub(resp, key), "chargingSchedulePeriod")
	if len(periods) == 0 {
		return 0, false
	}
	v, err := number(fmt.Sprint(periods[0]["limit"])) // a JSON number, as its text
	return v, err == nil
}

// readDevice asks a station for its configuration keys (1.6 GetConfiguration) or device model variables (2.x
// GetVariables) of the items at idx, in one request, and fills out.
func (st *station) readDevice(ctx context.Context, items []*pb.Item, idx []int, out []*pb.Value) {
	p := st.peer()
	now := time.Now().UnixMilli()
	bad := func(q uint32) {
		for _, i := range idx {
			if out[i] == nil {
				out[i] = drv.Bad(items[i].GetItemId(), q, now)
			}
		}
	}
	if p == nil {
		bad(drv.QualityNotConnected)
		return
	}
	s := &stationSession{st: st, p: p}
	ctx, cancel := context.WithTimeout(ctx, st.ep.cfg.timeout())
	defer cancel()
	addrs := make([]addr, len(idx))
	for j, i := range idx {
		addrs[j], _ = parse(items[i].GetAddress())
	}
	if s.v16() {
		var keys []any
		for _, a := range addrs {
			if a.point == ptConfig {
				keys = append(keys, a.arg)
			}
		}
		if len(keys) > 0 {
			resp, err := s.call(ctx, "GetConfiguration", doc{"key": keys})
			if err != nil {
				bad(drv.QualityBad)
				return
			}
			for _, k := range keys {
				st.del(ptConfig + "/" + k.(string))
			}
			for _, kv := range list(resp, "configurationKey") {
				st.set(ptConfig+"/"+str(kv, "key"), str(kv, "value"))
			}
		}
	} else {
		var ask []any
		for _, a := range addrs {
			if a.point == ptVariable {
				r := a.variable
				ask = append(ask, doc{"attributeType": r.attribute, "component": componentDoc(r), "variable": variableDoc(r)})
			}
		}
		if len(ask) > 0 {
			resp, err := s.call(ctx, "GetVariables", doc{"getVariableData": ask})
			if err != nil {
				bad(drv.QualityBad)
				return
			}
			for _, a := range addrs {
				if a.point == ptVariable {
					st.del(cacheKey(a))
				}
			}
			for _, res := range list(resp, "getVariableResult") {
				if str(res, "attributeStatus") != "Accepted" {
					continue
				}
				comp, vr := sub(res, "component"), sub(res, "variable")
				evse := sub(comp, "evse")
				e, _ := integer(evse, "id")
				c, _ := integer(evse, "connectorId")
				attr := orText(str(res, "attributeType"), "Actual")
				st.set(ptVariable+"/"+variableKey(str(comp, "name"), str(comp, "instance"), e, c, str(vr, "name"), str(vr, "instance"), attr), str(res, "attributeValue"))
			}
		}
	}
	for j, i := range idx {
		a := addrs[j]
		if (a.point == ptConfig) != s.v16() {
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, now)
			continue
		}
		v, ok := st.get(cacheKey(a))
		if !ok {
			out[i] = drv.Bad(items[i].GetItemId(), drv.QualityBad, now)
			continue
		}
		out[i] = pbValue(items[i], v)
	}
}

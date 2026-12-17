// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocppstation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	ocpp "github.com/otfabric/go-ocpp"

	"github.com/mod-bee/modbee-fabric/protocols/ocppmsg"
)

// dispatcher answers the central system's requests. A request that changes something is a write of its mapped tag
// through core's write path, answered Accepted when core wrote it and Rejected when it did not; a connector without
// that tag answers as a station that cannot do it. Requests the station has no part in are answered NotSupported.
type dispatcher struct{ s *Station }

func (d *dispatcher) Dispatch(ctx context.Context, p ocpp.Peer, name string, payload json.RawMessage) (json.RawMessage, error) {
	v := p.Version()
	if !ocppmsg.SentBy(v, ocpp.CSMS, name) {
		return nil, ocpp.NewCallError(ocpp.NotImplemented, name+" is not an action a central system sends")
	}
	if err := ocppmsg.ValidateRequest(v, name, payload); err != nil {
		return nil, ocppmsg.AsCallError(err)
	}
	req, err := ocppmsg.Decode(payload)
	if err != nil {
		return nil, ocpp.NewCallError(ocpp.FormatViolation, err.Error())
	}
	d.s.mu.Lock()
	d.s.stats.Received++
	d.s.mu.Unlock()
	resp, cerr := d.s.answer(ctx, v, name, req)
	if cerr != nil {
		return nil, cerr
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	if err := ocppmsg.ValidateResponse(v, name, raw); err != nil {
		d.s.fail("%s: the station's answer: %v", name, err)
		return nil, ocpp.NewCallError(ocpp.InternalError, "")
	}
	return raw, nil
}

// DispatchSend takes an OCPP 2.1 SEND: none comes from a central system.
func (d *dispatcher) DispatchSend(context.Context, ocpp.Peer, string, json.RawMessage) error {
	return nil
}

// write writes a mapped tag through core's write path (audited as the central system).
func (s *Station) write(ctx context.Context, p Point, value any) error {
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	rctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	cfg := s.config()
	if err := s.core.Call(rctx, http.MethodPost, "/write", map[string]any{"tagId": p.TagID, "value": value, "client": cfg.URL}, &out); err != nil {
		s.refused("%s: %v", p.Path, err)
		return err
	}
	if !out.OK {
		s.refused("%s: %s", p.Path, out.Error)
		return fmt.Errorf("%s", out.Error)
	}
	return nil
}

func (s *Station) refused(format string, a ...any) {
	s.mu.Lock()
	s.stats.Refused++
	s.mu.Unlock()
	s.fail(format, a...)
}

// writeFor writes value to connector n's tag of role; ok false when the connector has none.
func (s *Station) writeFor(ctx context.Context, n int, role string, value any) (found bool, err error) {
	p, ok := s.config().point(n, role)
	if !ok {
		return false, nil
	}
	if p.DataType == "bool" {
		value = truthy(value)
	}
	return true, s.write(ctx, p, value)
}

// accepted is the generic answer: Accepted when written, Rejected when refused or not mapped.
func accepted(found bool, err error) doc {
	if found && err == nil {
		return doc{"status": "Accepted"}
	}
	return doc{"status": "Rejected"}
}

func (s *Station) answer(ctx context.Context, v ocpp.Version, name string, req doc) (doc, error) {
	v16 := v == ocpp.V16
	connector := func(k16, k2 string) int {
		k := k2
		if v16 {
			k = k16
		}
		n, ok := ocppmsg.Int(req, k)
		if !ok {
			return 1
		}
		return n
	}
	switch name {
	case "RemoteStartTransaction":
		return accepted(s.writeFor(ctx, connector("connectorId", ""), "start", ocppmsg.Str(req, "idTag"))), nil
	case "RequestStartTransaction":
		return accepted(s.writeFor(ctx, connector("", "evseId"), "start", ocppmsg.Str(ocppmsg.Sub(req, "idToken"), "idToken"))), nil
	case "RemoteStopTransaction", "RequestStopTransaction":
		id := ocppmsg.Str(req, "transactionId")
		n, ok := s.connectorOfTransaction(id)
		if !ok {
			return doc{"status": "Rejected"}, nil
		}
		return accepted(s.writeFor(ctx, n, "stop", true)), nil
	case "UnlockConnector":
		found, err := s.writeFor(ctx, connector("connectorId", "evseId"), "unlock", true)
		switch {
		case found && err == nil:
			return doc{"status": "Unlocked"}, nil
		case !found && v16:
			return doc{"status": "NotSupported"}, nil
		case !found:
			return doc{"status": "UnknownConnector"}, nil
		}
		return doc{"status": "UnlockFailed"}, nil
	case "ChangeAvailability":
		n, kind := 0, ""
		if v16 {
			n, _ = ocppmsg.Int(req, "connectorId")
			kind = ocppmsg.Str(req, "type")
		} else {
			n, _ = ocppmsg.Int(ocppmsg.Sub(req, "evse"), "id")
			kind = ocppmsg.Str(req, "operationalStatus")
		}
		p, ok := s.config().point(n, "availability")
		if !ok {
			return doc{"status": "Rejected"}, nil
		}
		var val any = kind
		if p.DataType == "bool" {
			val = kind == "Operative"
		}
		if err := s.write(ctx, p, val); err != nil {
			return doc{"status": "Rejected"}, nil
		}
		return doc{"status": "Accepted"}, nil
	case "SetChargingProfile":
		n, limit, ok := profileLimit(v16, req)
		if !ok {
			return doc{"status": "Rejected"}, nil
		}
		return accepted(s.writeFor(ctx, n, "limit", limit)), nil
	case "GetCompositeSchedule":
		return s.compositeSchedule(v16, req), nil
	case "ClearChargingProfile":
		if len(s.config().points(0, "limit")) == 0 && !s.anyRole("limit") {
			return doc{"status": "Unknown"}, nil
		}
		return doc{"status": "Accepted"}, nil
	case "Reset":
		return accepted(s.writeFor(ctx, 0, "reset", ocppmsg.Str(req, "type"))), nil
	case "GetConfiguration":
		return s.getConfiguration(req), nil
	case "ChangeConfiguration":
		return doc{"status": s.setSetting(ctx, ocppmsg.Str(req, "key"), ocppmsg.Str(req, "value"))}, nil
	case "GetVariables":
		return s.getVariables(req), nil
	case "SetVariables":
		return s.setVariables(ctx, req), nil
	case "GetBaseReport":
		rid, _ := ocppmsg.Int(req, "requestId")
		ocpp.AfterResponse(ctx, func() { s.notifyReport(context.WithoutCancel(ctx), rid) })
		return doc{"status": "Accepted"}, nil
	case "TriggerMessage":
		return s.trigger(ctx, v16, req), nil
	case "ClearCache":
		return doc{"status": "Accepted"}, nil
	case "DataTransfer":
		return doc{"status": "UnknownVendorId"}, nil
	}
	return nil, ocpp.NewCallError(ocpp.NotSupported, "the gateway's station does not take "+name)
}

func (s *Station) anyRole(role string) bool {
	for _, p := range s.config().Points {
		if p.Role == role {
			return true
		}
	}
	return false
}

func (s *Station) connectorOfTransaction(id string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, t := range s.tx {
		if t == id {
			return n, true
		}
	}
	return 0, false
}

// profileLimit is a charging profile's connector and its first period's limit.
func profileLimit(v16 bool, req doc) (int, float64, bool) {
	var n int
	var schedule doc
	if v16 {
		n, _ = ocppmsg.Int(req, "connectorId")
		schedule = ocppmsg.Sub(ocppmsg.Sub(req, "csChargingProfiles"), "chargingSchedule")
	} else {
		n, _ = ocppmsg.Int(req, "evseId")
		ss := ocppmsg.List(ocppmsg.Sub(req, "chargingProfile"), "chargingSchedule")
		if len(ss) == 0 {
			return 0, 0, false
		}
		schedule = ss[0]
	}
	periods := ocppmsg.List(schedule, "chargingSchedulePeriod")
	if len(periods) == 0 {
		return 0, 0, false
	}
	f, err := strconv.ParseFloat(ocppmsg.Str(periods[0], "limit"), 64)
	return n, f, err == nil
}

// compositeSchedule answers GetCompositeSchedule with the connector's limit tag (or the station's, connector 0) as one
// period from now, in the unit asked for; Rejected when no limit tag has a value.
func (s *Station) compositeSchedule(v16 bool, req doc) doc {
	key := "evseId"
	if v16 {
		key = "connectorId"
	}
	n, _ := ocppmsg.Int(req, key)
	unit := ocppmsg.Str(req, "chargingRateUnit")
	if unit == "" {
		unit = "A"
	}
	cfg := s.config()
	for _, c := range []int{n, 0} {
		for _, p := range cfg.points(c, "limit") {
			v, ok := s.value(p.TagID)
			if !ok {
				continue
			}
			f, ok := toFloat(v)
			if !ok {
				continue
			}
			schedule := doc{"chargingRateUnit": unit, "chargingSchedulePeriod": []any{doc{"startPeriod": 0, "limit": f}}}
			if v16 {
				return doc{"status": "Accepted", "connectorId": n, "scheduleStart": time.Now().UTC().Format(time.RFC3339), "chargingSchedule": schedule}
			}
			schedule["evseId"], schedule["duration"], schedule["scheduleStart"] = n, 60, time.Now().UTC().Format(time.RFC3339)
			return doc{"status": "Accepted", "schedule": schedule}
		}
	}
	return doc{"status": "Rejected"}
}

// The station's own settings, answered without a tag: the heartbeat and meter intervals, its connectors.
const (
	keyHeartbeat = "HeartbeatInterval"
	keyMeter     = "MeterValueSampleInterval"
	keyConnector = "NumberOfConnectors"
	// The 2.x names of the same, as Component/Variable.
	varHeartbeat = "OCPPCommCtrlr/HeartbeatInterval"
	varMeter     = "SampledDataCtrlr/TxUpdatedInterval"
)

// setting is a setting's value and whether it may be changed; ok false when the station has no such setting.
func (s *Station) setting(key string) (val string, writable, ok bool) {
	s.mu.Lock()
	hb, mi, n := s.heartbeat, s.meterIntv, 0
	if s.cfg != nil {
		n = s.cfg.Connectors
	}
	s.mu.Unlock()
	switch strings.ToLower(key) {
	case strings.ToLower(keyHeartbeat), strings.ToLower(varHeartbeat):
		return strconv.Itoa(int(hb / time.Second)), true, true
	case strings.ToLower(keyMeter), strings.ToLower(varMeter):
		return strconv.Itoa(int(mi / time.Second)), true, true
	case strings.ToLower(keyConnector):
		return strconv.Itoa(max(n, 1)), false, true
	}
	p, found := s.config().configPoint(key)
	if !found {
		return "", false, false
	}
	v, good := s.value(p.TagID)
	if !good {
		return "", p.Writable, true
	}
	return fmt.Sprint(v), p.Writable, true
}

// setSetting sets a setting: Accepted, Rejected, or NotSupported for one the station does not have.
func (s *Station) setSetting(ctx context.Context, key, value string) string {
	secs, numErr := strconv.Atoi(strings.TrimSpace(value))
	switch strings.ToLower(key) {
	case strings.ToLower(keyHeartbeat), strings.ToLower(varHeartbeat):
		if numErr != nil || secs < 1 {
			return "Rejected"
		}
		s.mu.Lock()
		s.heartbeat = time.Duration(secs) * time.Second
		s.mu.Unlock()
		s.poke()
		return "Accepted"
	case strings.ToLower(keyMeter), strings.ToLower(varMeter):
		if numErr != nil || secs < 1 {
			return "Rejected"
		}
		s.mu.Lock()
		s.meterIntv = time.Duration(secs) * time.Second
		s.mu.Unlock()
		s.poke()
		return "Accepted"
	case strings.ToLower(keyConnector):
		return "Rejected"
	}
	p, found := s.config().configPoint(key)
	if !found {
		return "NotSupported"
	}
	if !p.Writable || s.write(ctx, p, value) != nil {
		return "Rejected"
	}
	return "Accepted"
}

// settingKeys are every setting the station has, by its name.
func (s *Station) settingKeys(v16 bool) []string {
	keys := []string{keyHeartbeat, keyMeter}
	if v16 {
		keys = append(keys, keyConnector)
	} else {
		keys = []string{varHeartbeat, varMeter}
	}
	for _, p := range s.config().Points {
		if p.Role == "config" {
			keys = append(keys, p.Key)
		}
	}
	return keys
}

func (s *Station) getConfiguration(req doc) doc {
	asked := []string{}
	if ks, ok := req["key"].([]any); ok {
		for _, k := range ks {
			asked = append(asked, fmt.Sprint(k))
		}
	}
	if len(asked) == 0 {
		asked = s.settingKeys(true)
	}
	known, unknown := []any{}, []any{}
	for _, k := range asked {
		val, writable, ok := s.setting(k)
		if !ok {
			unknown = append(unknown, k)
			continue
		}
		known = append(known, doc{"key": k, "readonly": !writable, "value": val})
	}
	out := doc{"configurationKey": known}
	if len(unknown) > 0 {
		out["unknownKey"] = unknown
	}
	return out
}

// variableName is a 2.x request's component and variable as a setting's key: Component/Variable.
func variableName(d doc) string {
	return ocppmsg.Str(ocppmsg.Sub(d, "component"), "name") + "/" + ocppmsg.Str(ocppmsg.Sub(d, "variable"), "name")
}

func (s *Station) getVariables(req doc) doc {
	var out []any
	for _, gv := range ocppmsg.List(req, "getVariableData") {
		res := doc{"component": gv["component"], "variable": gv["variable"]}
		if t := ocppmsg.Str(gv, "attributeType"); t != "" {
			res["attributeType"] = t
		}
		if t := ocppmsg.Str(gv, "attributeType"); t != "" && t != "Actual" {
			res["attributeStatus"] = "NotSupportedAttributeType"
		} else if val, _, ok := s.setting(variableName(gv)); ok {
			res["attributeStatus"], res["attributeValue"] = "Accepted", val
		} else {
			res["attributeStatus"] = "UnknownVariable"
		}
		out = append(out, res)
	}
	return doc{"getVariableResult": out}
}

func (s *Station) setVariables(ctx context.Context, req doc) doc {
	var out []any
	for _, sv := range ocppmsg.List(req, "setVariableData") {
		res := doc{"component": sv["component"], "variable": sv["variable"]}
		if t := ocppmsg.Str(sv, "attributeType"); t != "" {
			res["attributeType"] = t
		}
		switch status := s.setSetting(ctx, variableName(sv), ocppmsg.Str(sv, "attributeValue")); {
		case ocppmsg.Str(sv, "attributeType") != "" && ocppmsg.Str(sv, "attributeType") != "Actual":
			res["attributeStatus"] = "NotSupportedAttributeType"
		case status == "NotSupported":
			res["attributeStatus"] = "UnknownVariable"
		default:
			res["attributeStatus"] = status
		}
		out = append(out, res)
	}
	return doc{"setVariableResult": out}
}

// notifyReport answers GetBaseReport: every setting as a variable, in one NotifyReport.
func (s *Station) notifyReport(ctx context.Context, requestID int) {
	var data []any
	for _, k := range s.settingKeys(false) {
		comp, name, ok := strings.Cut(k, "/")
		if !ok {
			continue
		}
		val, writable, _ := s.setting(k)
		mut := "ReadOnly"
		if writable {
			mut = "ReadWrite"
		}
		data = append(data, doc{"component": doc{"name": comp}, "variable": doc{"name": name},
			"variableAttribute":       []any{doc{"type": "Actual", "value": val, "mutability": mut}},
			"variableCharacteristics": doc{"dataType": "string", "supportsMonitoring": false}})
	}
	req := doc{"requestId": requestID, "generatedAt": time.Now().UTC().Format(time.RFC3339), "seqNo": 0, "tbc": false}
	if len(data) > 0 {
		req["reportData"] = data
	}
	_, _ = s.call(ctx, "NotifyReport", req)
}

// trigger answers TriggerMessage and sends the message after the answer.
func (s *Station) trigger(ctx context.Context, v16 bool, req doc) doc {
	msg := ocppmsg.Str(req, "requestedMessage")
	n, has := ocppmsg.Int(req, "connectorId")
	if !v16 {
		n, has = ocppmsg.Int(ocppmsg.Sub(req, "evse"), "id")
	}
	bg := context.WithoutCancel(ctx)
	var send func()
	switch msg {
	case "Heartbeat":
		send = func() { _, _ = s.call(bg, "Heartbeat", doc{}) }
	case "BootNotification":
		send = func() { _ = s.boot(bg, nil) }
	case "MeterValues":
		send = func() { s.meterValues(bg) }
	case "StatusNotification":
		send = func() {
			cfg := s.config()
			for c := 0; c <= max(cfg.Connectors, 1); c++ {
				if has && c != n {
					continue
				}
				if st, ok := s.statusOf(cfg, c); ok {
					_ = s.statusNotification(bg, c, st)
				}
			}
		}
	default:
		return doc{"status": "NotImplemented"}
	}
	ocpp.AfterResponse(ctx, send)
	return doc{"status": "Accepted"}
}

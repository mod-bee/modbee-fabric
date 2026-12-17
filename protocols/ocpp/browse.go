// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ocpp

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/sdk/pb"
	ocpp "github.com/otfabric/go-ocpp"
)

// Browse lists one level: the stations that have connected; a station's points, its connectors and its folders; a
// connector's points and the measurands it has sent; a 1.6 station's configuration keys (GetConfiguration) or a 2.x
// station's device model (GetBaseReport, its NotifyReport answers); the messages it has sent; the actions it can be
// sent.
func (c *conn) Browse(ctx context.Context, req *pb.BrowseRequest, send func(*pb.BrowseNode) error) error {
	from := strings.Trim(strings.TrimSpace(req.GetFrom()), "/")
	nodes, err := c.browseLevel(ctx, from)
	if err != nil {
		return err
	}
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 5000
	}
	for i, n := range nodes {
		if i == limit {
			break
		}
		if err := send(n); err != nil {
			return err
		}
	}
	return nil
}

func folder(address, name, parent, description string) *pb.BrowseNode {
	return &pb.BrowseNode{Address: address, Name: name, Parent: parent, HasChildren: true, Description: description}
}

func point(address, name, parent string, w pb.WireType, writable bool, description string) *pb.BrowseNode {
	return &pb.BrowseNode{Address: address, Name: name, Parent: parent, Readable: true, Writable: writable, WireType: w, Description: description}
}

func command(address, name, parent string, w pb.WireType, description string) *pb.BrowseNode {
	return &pb.BrowseNode{Address: address, Name: name, Parent: parent, Readable: true, Writable: true, WireType: w, Description: description}
}

func (c *conn) browseLevel(ctx context.Context, from string) ([]*pb.BrowseNode, error) {
	if from == "" {
		c.ep.mu.Lock()
		ids := make([]string, 0, len(c.ep.stations))
		for id := range c.ep.stations {
			ids = append(ids, id)
		}
		c.ep.mu.Unlock()
		sort.Strings(ids)
		var out []*pb.BrowseNode
		for _, id := range ids {
			st := c.ep.known(id)
			d := "not connected"
			if st.peer() != nil {
				d = "OCPP " + st.versionText()
				if v, ok := st.get(ptBoot + "/vendor"); ok {
					d += ", " + fmt.Sprint(v.v)
				}
				if v, ok := st.get(ptBoot + "/model"); ok {
					d += " " + fmt.Sprint(v.v)
				}
			}
			out = append(out, folder(id, id, "", d))
		}
		return out, nil
	}
	id, rest, _ := strings.Cut(from, "/")
	st := c.ep.known(id)
	if st == nil {
		return nil, fmt.Errorf("no charging station %s has connected", id)
	}
	v16 := true
	if s := st.peer(); s != nil {
		v16 = s.Version() == ocpp.V16
	}
	switch {
	case rest == "":
		return st.browseStation(v16), nil
	case rest == ptBoot:
		var out []*pb.BrowseNode
		for _, f := range BootFields {
			if _, ok := st.get(ptBoot + "/" + f); ok {
				out = append(out, point(id+"/boot/"+f, f, from, pb.WireType_STRING, false, "What the station said at boot"))
			}
		}
		return append(out, point(id+"/boot", "BootNotification", from, pb.WireType_JSON, false, "The whole BootNotification")), nil
	case rest == ptConfig:
		return st.browseConfig(ctx, from)
	case rest == ptVariable:
		return st.browseVariables(ctx, from)
	case rest == ptLast:
		st.mu.Lock()
		names := make([]string, 0, len(st.actions))
		for n := range st.actions {
			names = append(names, n)
		}
		st.mu.Unlock()
		sort.Strings(names)
		out := make([]*pb.BrowseNode, 0, len(names))
		for _, n := range names {
			out = append(out, point(id+"/last/"+n, n, from, pb.WireType_JSON, false, "The last "+n+" the station sent"))
		}
		return out, nil
	case rest == ptCall:
		s := st.peer()
		if s == nil {
			return nil, fmt.Errorf("charging station %s is not connected", id)
		}
		var out []*pb.BrowseNode
		for _, n := range sortedActions(s.Version()) {
			out = append(out, command(id+"/call/"+n, n, from, pb.WireType_JSON, "Write a request to send "+n+"; reads its answer"))
		}
		return out, nil
	}
	where, tail, _ := strings.Cut(rest, "/")
	if _, _, ok := connectorOf(where); ok {
		if tail == ptMeter {
			keys := st.keys(where + "/" + ptMeter + "/")
			sort.Strings(keys)
			out := make([]*pb.BrowseNode, 0, len(keys))
			for _, k := range keys {
				out = append(out, point(id+"/"+k, strings.TrimPrefix(k, where+"/meter/"), from, pb.WireType_FLOAT64, false, "In its unit's base unit (Wh, W, A, V…)"))
			}
			return out, nil
		}
		return st.browseConnector(where, v16), nil
	}
	return nil, fmt.Errorf("%s: nothing to browse there", from)
}

func sortedActions(v ocpp.Version) []string {
	var out []string
	for n, a := range actions[v] {
		if !a.Send && (a.From == 0 || a.From == ocpp.CSMS) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (st *station) browseStation(v16 bool) []*pb.BrowseNode {
	id := st.id
	out := []*pb.BrowseNode{
		point(id+"/connected", "connected", id, pb.WireType_BOOL, false, "Whether the station is connected now"),
		point(id+"/version", "version", id, pb.WireType_STRING, false, "The OCPP version it speaks"),
		point(id+"/heartbeat", "heartbeat", id, pb.WireType_DATETIME, false, "Its last heartbeat"),
		point(id+"/firmwareStatus", "firmwareStatus", id, pb.WireType_STRING, false, "Its firmware update's state"),
		point(id+"/securityEvent", "securityEvent", id, pb.WireType_STRING, false, "Its last security event"),
		folder(id+"/boot", "Boot", id, "What it said when it started"),
	}
	if v16 {
		out = append(out, point(id+"/diagnosticsStatus", "diagnosticsStatus", id, pb.WireType_STRING, false, "Its diagnostics upload's state"),
			point(id+"/logStatus", "logStatus", id, pb.WireType_STRING, false, "Its log upload's state"),
			folder(id+"/config", "Configuration", id, "Its configuration keys"))
	} else {
		out = append(out, point(id+"/logStatus", "logStatus", id, pb.WireType_STRING, false, "Its log upload's state"),
			folder(id+"/variable", "Device model", id, "Its components and variables"))
	}
	st.mu.Lock()
	conns := make([]string, 0, len(st.connectors))
	for c := range st.connectors {
		if !strings.Contains(c, ".") {
			conns = append(conns, c)
		}
	}
	st.mu.Unlock()
	sort.Slice(conns, func(i, j int) bool { a, _ := strconv.Atoi(conns[i]); b, _ := strconv.Atoi(conns[j]); return a < b })
	for _, c := range conns {
		name := "Connector " + c
		if !v16 {
			name = "EVSE " + c
		}
		if c == "0" {
			name = "Station (0)"
		}
		out = append(out, folder(id+"/"+c, name, id, ""))
	}
	out = append(out,
		command(id+"/reset", "reset", id, pb.WireType_STRING, "Write the reset's type (Soft or Hard; 2.x Immediate or OnIdle)"),
		command(id+"/trigger", "trigger", id, pb.WireType_STRING, "Write a message's name to have the station send it"),
		command(id+"/clearCache", "clearCache", id, pb.WireType_STRING, "Write anything to clear its authorization cache"),
		command(id+"/firmware", "firmware", id, pb.WireType_STRING, "Write a firmware's URL to update it"),
		command(id+"/diagnostics", "diagnostics", id, pb.WireType_STRING, "Write a URL to have it upload its diagnostics there"),
		command(id+"/localList", "localList", id, pb.WireType_JSON, "Write a list of tokens: its local authorization list"),
		folder(id+"/last", "Messages", id, "The last message of each kind it sent"),
		folder(id+"/call", "Requests", id, "Every request the central system can send it"))
	return out
}

func (st *station) browseConnector(where string, v16 bool) []*pb.BrowseNode {
	id := st.id
	at := id + "/" + where
	out := []*pb.BrowseNode{point(at+"/status", "status", at, pb.WireType_STRING, false, "Its status")}
	if v16 {
		out = append(out, point(at+"/errorCode", "errorCode", at, pb.WireType_STRING, false, "Its error code (NoError when none)"),
			point(at+"/info", "info", at, pb.WireType_STRING, false, "The station's words about its error"),
			point(at+"/vendorErrorCode", "vendorErrorCode", at, pb.WireType_STRING, false, "The maker's error code"))
	}
	if strings.Contains(where, ".") {
		return append(out, command(at+"/unlock", "unlock", at, pb.WireType_STRING, "Write anything to unlock this connector"),
			command(at+"/availability", "availability", at, pb.WireType_STRING, "Write Operative or Inoperative"))
	}
	st.mu.Lock()
	var plugs []string
	for c := range st.connectors {
		if strings.HasPrefix(c, where+".") {
			plugs = append(plugs, c)
		}
	}
	st.mu.Unlock()
	sort.Strings(plugs)
	for _, p := range plugs {
		out = append(out, folder(id+"/"+p, "Connector "+strings.TrimPrefix(p, where+"."), at, ""))
	}
	out = append(out, folder(at+"/meter", "Meter values", at, "Every measurand it has sent"))
	for _, f := range TransactionFields {
		w := pb.WireType_STRING
		switch f {
		case "active":
			w = pb.WireType_BOOL
		case "start", "stop":
			w = pb.WireType_DATETIME
		case "meterStart", "meterStop":
			w = pb.WireType_FLOAT64
		}
		out = append(out, point(at+"/transaction/"+f, "transaction "+f, at, w, false, "Its transaction"))
	}
	return append(out,
		command(at+"/start", "start", at, pb.WireType_STRING, "Write an idTag to start a charge"),
		command(at+"/stop", "stop", at, pb.WireType_STRING, "Write anything to stop its transaction"),
		command(at+"/unlock", "unlock", at, pb.WireType_STRING, "Write anything to unlock its connector"),
		command(at+"/availability", "availability", at, pb.WireType_STRING, "Write Operative or Inoperative"),
		point(at+"/limit/A", "limit (A)", at, pb.WireType_FLOAT64, true, "Write a current limit in amperes"),
		point(at+"/limit/W", "limit (W)", at, pb.WireType_FLOAT64, true, "Write a power limit in watts"),
		command(at+"/clearLimit", "clearLimit", at, pb.WireType_STRING, "Write anything to clear the gateway's limit"),
		command(at+"/reserve", "reserve", at, pb.WireType_STRING, "Write an idTag to reserve it"),
		command(at+"/cancelReservation", "cancelReservation", at, pb.WireType_STRING, "Write anything to cancel the gateway's reservation"),
		command(at+"/trigger", "trigger", at, pb.WireType_STRING, "Write a message's name to have it send it for this connector"))
}

func (st *station) browseConfig(ctx context.Context, from string) ([]*pb.BrowseNode, error) {
	p := st.peer()
	if p == nil {
		return nil, fmt.Errorf("charging station %s is not connected", st.id)
	}
	resp, err := call(ctx, p, ocpp.CSMS, "GetConfiguration", doc{})
	if err != nil {
		return nil, err
	}
	var out []*pb.BrowseNode
	for _, kv := range list(resp, "configurationKey") {
		k := str(kv, "key")
		if _, ok := kv["value"]; ok {
			st.set(ptConfig+"/"+k, str(kv, "value"))
		}
		out = append(out, point(st.id+"/config/"+k, k, from, pb.WireType_STRING, str(kv, "readonly") != "true", ""))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// browseVariables asks for the station's full device model and lists every variable attribute it reports.
func (st *station) browseVariables(ctx context.Context, from string) ([]*pb.BrowseNode, error) {
	p := st.peer()
	if p == nil {
		return nil, fmt.Errorf("charging station %s is not connected", st.id)
	}
	rid := nextRequest()
	parts, done := st.ep.awaitReport(rid)
	defer done()
	resp, err := call(ctx, p, ocpp.CSMS, "GetBaseReport", doc{"requestId": rid, "reportBase": "FullInventory"})
	if err != nil {
		return nil, err
	}
	if _, err := accepted(resp); err != nil {
		return nil, err
	}
	var out []*pb.BrowseNode
	wait := time.NewTimer(30 * time.Second)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return out, nil
		case <-wait.C:
			return out, nil
		case part := <-parts:
			for _, rd := range list(part, "reportData") {
				comp, vr := sub(rd, "component"), sub(rd, "variable")
				evse := sub(comp, "evse")
				e, _ := integer(evse, "id")
				c, _ := integer(evse, "connectorId")
				ch := sub(rd, "variableCharacteristics")
				for _, a := range list(rd, "variableAttribute") {
					key := variableKey(str(comp, "name"), str(comp, "instance"), e, c, str(vr, "name"), str(vr, "instance"), str(a, "type"))
					cKey, vKey, _ := strings.Cut(key, "/")
					addr := st.id + "/variable/" + cKey + "/" + vKey
					if strings.HasSuffix(addr, ":Actual") {
						addr = strings.TrimSuffix(addr, ":Actual")
					}
					desc := str(ch, "dataType")
					if u := str(ch, "unit"); u != "" {
						desc += " (" + u + ")"
					}
					out = append(out, point(addr, cKey+" "+vKey, from, pb.WireType_STRING, str(a, "mutability") != "ReadOnly", desc))
				}
			}
			if tbc, _ := part["tbc"].(bool); !tbc {
				sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
				return out, nil
			}
		}
	}
}

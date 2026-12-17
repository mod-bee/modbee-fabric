// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

// The gateway's methods, on Objects/Gateway when methods are on: WriteWithReason(Tag NodeId, Value, Reason String)
// writes a tag through the gateway's write path as a Write does, with the reason in its audit entry (who wrote it,
// from which client, and why). The tag's write roles decide, as for a Write.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"
)

const maxReason = 500

// methodNodes are the method nodes the server adds.
type methodNodes struct {
	write *server.Node
}

func (s *Server) writeMethodID() *ua.NodeID {
	return ua.NewStringNodeID(s.ns.ID(), "Gateway.WriteWithReason")
}

// setMethods adds or removes the gateway's methods.
func (s *Server) setMethods(on bool) {
	s.spaceMu.Lock()
	defer s.spaceMu.Unlock()
	if !on {
		if s.methods != nil {
			s.ns.DeleteNode(s.methods.write.ID())
			s.methods = nil
		}
		return
	}
	if s.methods != nil {
		return
	}
	gw := s.folders[""]
	m := server.NewFolderNode(s.writeMethodID(), "WriteWithReason")
	m.SetNodeClass(ua.NodeClassMethod)
	m.SetDescription("Writes a tag through the gateway's write path with a reason, kept in the gateway's audit of writes.", "en")
	s.ns.AddNode(m)
	gw.AddRef(m, id.HasComponent, true)
	if err := m.SetMethodArguments(
		[]*ua.Argument{
			{Name: "Tag", DataType: ua.NewNumericNodeID(0, id.NodeID), ValueRank: -1, Description: ua.NewLocalizedText("The tag's variable.")},
			{Name: "Value", DataType: ua.NewNumericNodeID(0, id.BaseDataType), ValueRank: -2, Description: ua.NewLocalizedText("The value, of the tag's data type.")},
			{Name: "Reason", DataType: ua.NewNumericNodeID(0, id.String), ValueRank: -1, Description: ua.NewLocalizedText("Why it is written (at most 500 characters).")},
		}, nil); err != nil {
		s.cfg.Logf("the method WriteWithReason: %v", err)
	}
	s.srv.RegisterMethod(gw.ID(), m.ID(), s.writeWithReason)
	s.methods = &methodNodes{write: m}
}

// writeWithReason is the handler of WriteWithReason.
func (s *Server) writeWithReason(ctx context.Context, _, _ *ua.NodeID, args []*ua.Variant) ([]*ua.Variant, ua.StatusCode) {
	who := s.callerOf(ctx)
	if who == nil || who.role == roleViewer {
		return nil, ua.StatusBadUserAccessDenied
	}
	if len(args) < 3 {
		return nil, ua.StatusBadArgumentsMissing
	}
	nid, ok := args[0].Value().(*ua.NodeID)
	reason, _ := args[2].Value().(string)
	reason = strings.TrimSpace(reason)
	if !ok || reason == "" || len(reason) > maxReason {
		return nil, ua.StatusBadInvalidArgument
	}
	t := s.tagOf(nid)
	if t == nil {
		return nil, ua.StatusBadNodeIDUnknown
	}
	if t.ReadOnly {
		return nil, ua.StatusBadNotWritable
	}
	if !slices.Contains(t.WriteRoles, who.role) {
		return nil, ua.StatusBadUserAccessDenied
	}
	v, ok := fromVariant(t.DataType, args[1])
	if !ok {
		return nil, ua.StatusBadTypeMismatch
	}
	var out struct {
		Value   any `json:"value"`
		Quality int `json:"quality"`
	}
	cctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := s.cfg.Core.Call(cctx, http.MethodPost, "/write", map[string]any{"tagId": t.ID, "value": v, "user": who.user, "client": who.client, "reason": reason}, &out)
	var ce *northbound.Error
	switch {
	case err == nil:
	case errors.As(err, &ce) && ce.Status == http.StatusBadRequest:
		return nil, ua.StatusBadOutOfRange
	case errors.As(err, &ce) && ce.Status == http.StatusForbidden:
		return nil, ua.StatusBadUserAccessDenied
	case errors.As(err, &ce) && ce.Status == http.StatusNotFound:
		return nil, ua.StatusBadNodeIDUnknown
	default:
		s.cfg.Logf("the write of %s by %s failed: %v", t.Path, who.user, err)
		return nil, ua.StatusBadCommunicationError
	}
	s.takeValues([]northbound.Value{{ID: t.ID, V: out.Value, Q: out.Quality, T: time.Now().UnixMilli()}})
	return nil, ua.StatusOK
}

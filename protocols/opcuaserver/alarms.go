// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

// The gateway's alarms as OPC UA Alarms & Conditions (Part 9): each alarm rule of a tag is an AlarmConditionType
// condition whose source is the tag's variable (ns=1;s=alarm/<tagId>/<ruleId>). Its state is the gateway's: active,
// acknowledged, the priority as the severity (Diagnostic 0 … Critical 4 → 100 … 900) and the message. A client
// acknowledges through the gateway's own acknowledgement (its user's role decides; a note where the alarm asks for
// one), so the gateway's pages and the platform see who did it. AddComment is kept on the condition (Comment,
// ClientUserId) and written to the gateway's log. ConditionRefresh, the event fields and the audit of every call are
// the library's.

import (
	"context"
	"errors"
	"net/http"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
	"github.com/otfabric/go-opcua/id"
	"github.com/otfabric/go-opcua/server"
	"github.com/otfabric/go-opcua/ua"
)

// alarm is one alarm rule of a tag as core lists it, with its live state.
type alarm struct {
	// ID is the live alarm's id ("" while the rule's alarm is not active and nothing waits for an acknowledgement).
	ID             string `json:"id"`
	TagID          string `json:"tagId"`
	RuleID         string `json:"ruleId"`
	Name           string `json:"name"`
	Message        string `json:"message"`
	Priority       int    `json:"priority"`
	AckRequired    bool   `json:"ackRequired"`
	RequireAckNote bool   `json:"requireAckNote"`
	Active         bool   `json:"active"`
	Acked          bool   `json:"acked"`
}

// condition is a served alarm: its condition, the tag it is on and the live alarm it acknowledges.
type condition struct {
	c      *server.Condition
	source *ua.NodeID
	row    alarm
	// ackedAt is the number of the client's acknowledgement core took last for this alarm (Server.acks); 0: none.
	ackedAt uint64
}

func alarmKey(a alarm) string { return a.TagID + "/" + a.RuleID }

// severityOf is the gateway's priority (0 Diagnostic … 4 Critical) as an OPC UA severity (1–1000).
func severityOf(priority int) uint16 {
	if priority < 0 {
		priority = 0
	}
	if priority > 4 {
		priority = 4
	}
	return uint16(100 + 200*priority)
}

// ackedOf is what OPC UA shows as acknowledged: an alarm that needs no acknowledgement always is.
func ackedOf(a alarm) bool { return a.Acked || !a.AckRequired || a.ID == "" }

// syncAlarms takes the alarm rules and their state from core: a new rule gets its condition, a changed state is
// reported as a condition event, a rule (or its tag) that is gone loses its condition. With alarms off, none is served.
// It runs on Run's loop only (the conditions change nowhere else) and calls the library holding none of the server's
// locks: the library calls back (Acknowledge) while it holds its own.
func (s *Server) syncAlarms(ctx context.Context) error {
	s.condMu.Lock()
	asked := s.acks
	s.condMu.Unlock()
	var list []alarm
	if s.settings().Alarms {
		cctx, cancel := context.WithTimeout(ctx, requestBudget)
		defer cancel()
		if err := s.cfg.Core.Call(cctx, http.MethodGet, "/alarms", nil, &list); err != nil {
			return err
		}
	}
	s.mu.Lock()
	sources := make(map[string]*served, len(list))
	for _, a := range list {
		if t := s.tags[a.TagID]; t != nil {
			sources[a.TagID] = t
		}
	}
	s.mu.Unlock()
	seen := make(map[string]bool, len(list))
	for _, a := range list {
		t := sources[a.TagID]
		if t == nil {
			continue
		}
		k := alarmKey(a)
		seen[k] = true
		s.condMu.Lock()
		had := s.conditions[k]
		s.condMu.Unlock()
		if had != nil && !had.source.Equal(t.node.ID()) {
			s.dropCondition(k, had)
			had = nil
		}
		if had == nil {
			c, err := s.addCondition(a, t)
			if err != nil {
				s.cfg.Logf("the alarm %s of %s: %v", a.Name, t.tag.Path, err)
				continue
			}
			s.condMu.Lock()
			s.conditions[k] = &condition{c: c, source: t.node.ID(), row: a}
			s.condMu.Unlock()
			continue
		}
		s.condMu.Lock()
		before := had.row
		if !a.Acked && a.ID == before.ID && had.ackedAt > asked {
			// Core answered before it took a client's acknowledgement of this alarm: the alarm is acknowledged.
			a.Acked = true
		}
		had.row = a
		s.condMu.Unlock()
		if before.Active == a.Active && ackedOf(before) == ackedOf(a) && before.Priority == a.Priority && before.Message == a.Message {
			continue
		}
		active, acked, sev, msg := a.Active, ackedOf(a), severityOf(a.Priority), a.Message
		u := server.ConditionUpdate{Active: &active, Severity: &sev, Message: &msg}
		if st := had.c.State(); st.Acked != acked {
			u.Acked = &acked
		}
		if err := had.c.Update(u); err != nil {
			s.cfg.Logf("the alarm %s of %s: %v", a.Name, t.tag.Path, err)
		}
	}
	s.condMu.Lock()
	var gone []string
	for k := range s.conditions {
		if !seen[k] {
			gone = append(gone, k)
		}
	}
	s.condMu.Unlock()
	for _, k := range gone {
		s.condMu.Lock()
		had := s.conditions[k]
		s.condMu.Unlock()
		s.dropCondition(k, had)
	}
	return nil
}

// dropCondition removes a served alarm's condition.
func (s *Server) dropCondition(k string, had *condition) {
	_ = s.srv.RemoveCondition(had.c.NodeID())
	s.condMu.Lock()
	delete(s.conditions, k)
	s.condMu.Unlock()
}

// dropConditionsOf removes the conditions whose source is one of these nodes (tags whose node goes).
func (s *Server) dropConditionsOf(sources []*ua.NodeID) {
	s.condMu.Lock()
	type one struct {
		k   string
		had *condition
	}
	var out []one
	for k, had := range s.conditions {
		for _, src := range sources {
			if had.source.Equal(src) {
				out = append(out, one{k, had})
				break
			}
		}
	}
	s.condMu.Unlock()
	for _, o := range out {
		s.dropCondition(o.k, o.had)
	}
}

// addCondition makes an alarm's condition on its tag's variable.
func (s *Server) addCondition(a alarm, t *served) (*server.Condition, error) {
	key := alarmKey(a)
	c, err := s.srv.AddCondition(server.ConditionConfig{
		Type:       ua.NewNumericNodeID(0, id.AlarmConditionType),
		NodeID:     ua.NewStringNodeID(s.ns.ID(), "alarm/"+key),
		Namespace:  s.ns,
		Name:       a.Name,
		Source:     t.node.ID(),
		SourceName: t.tag.Path,
		Severity:   severityOf(a.Priority),
		Message:    a.Message,
		OnAcknowledge: func(ctx context.Context, _ *server.Condition, comment *ua.LocalizedText) ua.StatusCode {
			return s.acknowledge(ctx, key, comment)
		},
		OnAddComment: func(ctx context.Context, c *server.Condition, comment *ua.LocalizedText) ua.StatusCode {
			who := s.callerOf(ctx)
			if who == nil {
				return ua.StatusBadUserAccessDenied
			}
			text := ""
			if comment != nil {
				text = comment.Text
			}
			s.cfg.Logf("a comment on the alarm %s of %s by %s (%s): %s", c.Name(), t.tag.Path, who.user, who.client, text)
			return ua.StatusOK
		},
	})
	if err != nil {
		return nil, err
	}
	active, acked := a.Active, ackedOf(a)
	if active || !acked {
		if err := c.Update(server.ConditionUpdate{Active: &active, Acked: &acked}); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// acknowledge is a client's Acknowledge: the gateway's acknowledgement of the live alarm, as the session's user.
func (s *Server) acknowledge(ctx context.Context, key string, comment *ua.LocalizedText) ua.StatusCode {
	who := s.callerOf(ctx)
	if who == nil || who.role == roleViewer {
		return ua.StatusBadUserAccessDenied
	}
	s.condMu.Lock()
	var liveID string
	if had := s.conditions[key]; had != nil {
		liveID = had.row.ID
	}
	s.condMu.Unlock()
	if liveID == "" {
		return ua.StatusBadConditionBranchAlreadyAcked
	}
	note := ""
	if comment != nil {
		note = comment.Text
	}
	var out struct {
		Acknowledged int `json:"acknowledged"`
	}
	cctx, cancel := context.WithTimeout(ctx, requestBudget)
	defer cancel()
	err := s.cfg.Core.Call(cctx, http.MethodPost, "/alarms/ack", map[string]any{"id": liveID, "user": who.user, "client": who.client, "note": note}, &out)
	var ce *northbound.Error
	switch {
	case err == nil:
	case errors.As(err, &ce) && ce.Status == http.StatusBadRequest:
		// A note the alarm asks for is missing.
		return ua.StatusBadInvalidArgument
	case errors.As(err, &ce) && ce.Status == http.StatusForbidden:
		return ua.StatusBadUserAccessDenied
	default:
		s.cfg.Logf("the acknowledgement of %s by %s failed: %v", key, who.user, err)
		return ua.StatusBadCommunicationError
	}
	s.condMu.Lock()
	s.acks++
	if had := s.conditions[key]; had != nil {
		had.row.Acked = true
		had.ackedAt = s.acks
	}
	s.condMu.Unlock()
	return ua.StatusOK
}

// callerOf is who calls a method: the session's user, or nil.
func (s *Server) callerOf(ctx context.Context) *sessionUser {
	mc, ok := server.MethodCallerFromContext(ctx)
	if !ok || mc.SessionID == nil {
		return nil
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	return s.sessions[mc.SessionID.String()]
}

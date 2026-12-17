// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package opcuaserver

import "testing"

// The publisher's state as the card shows it: off with none asked for, failing with the reason it could not start.
func TestThePubSubPublisherSaysHowItIsDoing(t *testing.T) {
	s := &Server{}
	if got := s.pubSubStatus(); got.State != "off" || got.Error != "" {
		t.Fatalf("no publisher: %+v", got)
	}
	s.pubErr = "the broker refused the login"
	if got := s.pubSubStatus(); got.State != "failing" || got.Error != "the broker refused the login" {
		t.Fatalf("a publisher that could not start: %+v", got)
	}
}

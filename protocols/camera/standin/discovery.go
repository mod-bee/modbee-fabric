// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package standin

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// Found is what the camera says of itself when it is looked for.
type Found struct {
	ID     string // urn:uuid:…
	XAddrs string // the device service's addresses; {host} is the address of the network it is asked on
	Scopes string
	Types  string
}

// DefaultFound answers for a camera at a port.
func DefaultFound(port int) Found {
	return Found{ID: "urn:uuid:00000000-0000-4000-8000-000000000001", Types: "dn:NetworkVideoTransmitter tds:Device",
		XAddrs: fmt.Sprintf("http://{host}:%d%s", port, devicePath),
		Scopes: "onvif://www.onvif.org/type/video_encoder onvif://www.onvif.org/Profile/Streaming onvif://www.onvif.org/name/Two%20Eyes%20camera onvif://www.onvif.org/hardware/Two%20Eyes onvif://www.onvif.org/location/nowhere"}
}

// Match is the answer to a question whose message id was `to`.
func (f Found) Match(to, host string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" xmlns:dn="http://www.onvif.org/ver10/network/wsdl" xmlns:tds="http://www.onvif.org/ver10/device/wsdl"><s:Header><a:RelatesTo>` +
		to + `</a:RelatesTo><a:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/ProbeMatches</a:Action></s:Header><s:Body><d:ProbeMatches><d:ProbeMatch><a:EndpointReference><a:Address>` + f.ID +
		`</a:Address></a:EndpointReference><d:Types>` + f.Types + `</d:Types><d:Scopes>` + f.Scopes + `</d:Scopes><d:XAddrs>` + strings.ReplaceAll(f.XAddrs, "{host}", host) +
		`</d:XAddrs><d:MetadataVersion>1</d:MetadataVersion></d:ProbeMatch></d:ProbeMatches></s:Body></s:Envelope>`
}

// ServeDiscovery answers the searches that reach a socket (one that joined the discovery group, or a test's own) until
// it is closed.
func ServeDiscovery(s *net.UDPConn, f Found) error {
	buf := make([]byte, 64<<10)
	for {
		n, from, err := s.ReadFromUDPAddrPort(buf)
		if err != nil {
			return err
		}
		q := string(buf[:n])
		if !strings.Contains(q, "/ws/2005/04/discovery/Probe<") {
			continue
		}
		for _, kind := range strings.Fields(f.Types) {
			if strings.Contains(q, ":"+kind[strings.LastIndex(kind, ":")+1:]+"</") {
				_, _ = s.WriteToUDPAddrPort([]byte(f.Match(element(q, "MessageID"), hostFor(from.Addr()))), from)
				break
			}
		}
	}
}

// hostFor is this machine's address on the network an asker is on.
func hostFor(asker netip.Addr) string {
	c, err := net.Dial("udp", net.JoinHostPort(asker.Unmap().String(), "9"))
	if err != nil {
		return "127.0.0.1"
	}
	defer func() { _ = c.Close() }()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

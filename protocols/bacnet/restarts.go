// SPDX-License-Identifier: AGPL-3.0-only

package bacnet

import (
	"fmt"
	"net"
	"sync"

	"github.com/otfabric/go-bacnet/client"
)

// A device that restarts has forgotten its COV subscriptions (ASHRAE 135 clause 19.3), and says so when its restart is
// complete: an UnconfirmedCOVNotification with process identifier 0 for its Device object (System_Status,
// Time_Of_Device_Restart, Last_Restart_Reason) to the recipients of its Restart_Notification_Recipients, by default a
// broadcast on its local network (clause 12.11.42). A connection that sends from the BACnet port ("standard"), or over
// BACnet/SC, or as a foreign device, hears it on its own client. One that sends from another port does not: the
// broadcast goes to the BACnet port. For those this program listens on the port at each broadcast address of the
// host's networks (and at 255.255.255.255): a socket there takes the broadcasts and no unicast, beside the program's
// sockets on every address of the port (all bound with SO_REUSEADDR; internal/bacnetport keeps one of those).

// restartListeners: the program's listeners on one BACnet/IP port, shared by the connections that use them.
type restartListeners struct {
	clients []*client.Client
	hearers map[*conn]struct{}
}

var (
	restartMu sync.Mutex
	restartOn = map[int]*restartListeners{}
)

// hearRestarts tells c of the restart notifications broadcast to port, until stop. The listeners open with the first
// connection and close with the last. A broadcast address that cannot be bound (another program holds the port on
// every address without SO_REUSEADDR) is left out; the error says which, nil when every one opened.
func hearRestarts(port int, c *conn) (stop func(), err error) {
	restartMu.Lock()
	defer restartMu.Unlock()
	l := restartOn[port]
	if l == nil {
		l = &restartListeners{hearers: map[*conn]struct{}{}}
		var failed []error
		for _, addr := range broadcastAddrs() {
			cl, err := client.New(client.WithLocalAddr(fmt.Sprintf("%s:%d", addr, port)), client.WithPort(port), client.WithReuseAddr(),
				client.WithUnsubscribedCOVHandler(func(d client.UnsubscribedCOVDelivery) { tellRestart(port, d) }))
			if err != nil {
				failed = append(failed, fmt.Errorf("%s: %w", addr, err))
				continue
			}
			l.clients = append(l.clients, cl)
		}
		if len(failed) > 0 {
			err = fmt.Errorf("restart notifications on port %d not heard at %v", port, failed)
		}
		restartOn[port] = l
	}
	l.hearers[c] = struct{}{}
	return func() {
		restartMu.Lock()
		defer restartMu.Unlock()
		delete(l.hearers, c)
		if len(l.hearers) == 0 && restartOn[port] == l {
			delete(restartOn, port)
			for _, cl := range l.clients {
				_ = cl.Close()
			}
		}
	}, err
}

// restartHeard, when set (a test), is told of each restart notification the listeners hear.
var restartHeard func(port int, d client.UnsubscribedCOVDelivery)

// tellRestart hands a restart notification to the connections listening on port.
func tellRestart(port int, d client.UnsubscribedCOVDelivery) {
	if !d.Restart() {
		return
	}
	if restartHeard != nil {
		restartHeard(port, d)
	}
	restartMu.Lock()
	var to []*conn
	if l := restartOn[port]; l != nil {
		for c := range l.hearers {
			to = append(to, c)
		}
	}
	restartMu.Unlock()
	for _, c := range to {
		c.onUnsubscribedCOV(d)
	}
}

// broadcastAddrs: the IPv4 broadcast address of each network of the host's interfaces that are up, can broadcast and
// are not a loopback, and the limited broadcast 255.255.255.255.
func broadcastAddrs() []string {
	out := []string{"255.255.255.255"}
	ifs, err := net.Interfaces()
	if err != nil {
		return out
	}
	seen := map[string]bool{}
	for _, ifi := range ifs {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagBroadcast == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil || len(n.Mask) != net.IPv4len && len(n.Mask) != net.IPv6len {
				continue
			}
			ip, mask := n.IP.To4(), n.Mask[len(n.Mask)-net.IPv4len:]
			b := make(net.IP, net.IPv4len)
			for i := range b {
				b[i] = ip[i] | ^mask[i]
			}
			if s := b.String(); !seen[s] && s != "255.255.255.255" {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// onUnsubscribedCOV: a notification without a subscription. The device's restart notification makes the
// subscriptions' COV subscriptions again.
func (c *conn) onUnsubscribedCOV(d client.UnsubscribedCOVDelivery) {
	if !d.Restart() || !c.sentBy(d) {
		return
	}
	c.mu.Lock()
	runs := make([]*covRun, 0, len(c.runs))
	for r := range c.runs {
		runs = append(runs, r)
	}
	c.mu.Unlock()
	for _, r := range runs {
		go r.restarted()
	}
}

// sentBy: the notification is the connection's device's: its instance, when the connection names it, else the path
// the device is reached by.
func (c *conn) sentBy(d client.UnsubscribedCOVDelivery) bool {
	if c.cfg.DeviceInstance != nil {
		return d.Notification.InitiatingDevice.Instance == uint32(*c.cfg.DeviceInstance)
	}
	t := d.Target()
	return t.Endpoint.Equal(c.target.Endpoint) && t.Address.Equal(c.target.Address)
}

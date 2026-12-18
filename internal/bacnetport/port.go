// SPDX-License-Identifier: AGPL-3.0-only

// Package bacnetport keeps this program to one socket on every address of a BACnet/IP port. The program's BACnet
// sockets bind with SO_REUSEADDR, so that the listeners for devices' restart notifications (ASHRAE 135 clause 19.3,
// a broadcast on the local network) share the port on its broadcast addresses; two sockets on every address would
// then share the port's unicasts in a way the system chooses, where before the second was refused (EADDRINUSE). Hold
// refuses it again.
package bacnetport

import (
	"fmt"
	"sync"
)

var (
	mu   sync.Mutex
	held = map[int]string{}
)

// Hold claims port's every-address socket for who (a BACnet connection, the BACnet server); release gives it back.
// The port is refused while another holds it.
func Hold(port int, who string) (release func(), err error) {
	mu.Lock()
	defer mu.Unlock()
	if by, ok := held[port]; ok {
		return nil, fmt.Errorf("BACnet port %d is taken by %s", port, by)
	}
	held[port] = who
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			delete(held, port)
			mu.Unlock()
		})
	}, nil
}

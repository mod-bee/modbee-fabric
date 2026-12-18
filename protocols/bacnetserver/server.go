// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package bacnetserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-bacnet"
	"github.com/otfabric/go-bacnet/bbmd"
	"github.com/otfabric/go-bacnet/bip"
	"github.com/otfabric/go-bacnet/bvlc"
	"github.com/otfabric/go-bacnet/sc"
	"github.com/otfabric/go-bacnet/server"
	"github.com/otfabric/go-bacnet/server/object"
	"github.com/otfabric/go-bacnet/service"

	"github.com/mod-bee/modbee-fabric/internal/bacnetport"
	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

const (
	vendorName   = "ModBee"
	modelName    = "ModBee Gateway"
	writeBudget  = 10 * time.Second
	recentClient = 5 * time.Minute
)

// Server is the BACnet device: the go-bacnet server and the objects of the config it serves.
type Server struct {
	core    *northbound.Core
	port    int
	iface   string
	version string
	logf    func(string, ...any)
	stats   *stats
	// listen opens the server's UDP socket (a test's may be another).
	listen func() (bip.Transport, error)

	mu   sync.Mutex
	cfg  Config
	have bool
	dev  *object.Device
	srv  *server.Server
	bb   *bbmd.BBMD
	// link is the BACnet/SC datalink (nil on BACnet/IP).
	link     *scLink
	overSC   atomic.Bool
	identity string
	points   map[bacnet.ObjectIdentifier]*served
	byTag    map[string][]*served               // the objects of each tag
	others   map[bacnet.ObjectIdentifier]string // Notification Class, Trend Logs, Structured Views: their signatures
	values   map[string]northbound.Value
	stale    bool
	// recipientsBy is who last changed the Notification Class's Recipient_List (a client's write).
	recipientsBy string
	recipients   chan struct{}
}

// served is one row of the map and its object.
type served struct {
	p    Point
	obj  valued
	sig  string
	seen *northbound.Value
}

// New is a server that has not started: Apply starts it with its first config.
func New(core *northbound.Core, port int, iface, version string, logf func(string, ...any)) *Server {
	s := &Server{core: core, port: port, iface: iface, version: version, logf: logf, stats: newStats(),
		values: map[string]northbound.Value{}, recipients: make(chan struct{}, 1)}
	s.listen = func() (bip.Transport, error) {
		name, _, err := interfaceOf(iface)
		if err != nil {
			return nil, err
		}
		// the program's BACnet sockets share the port with its listeners for devices' restart notifications
		// (SO_REUSEADDR); one of them on every address of it
		release, err := bacnetport.Hold(port, "a BACnet connection that sends from it")
		if err != nil {
			return nil, err
		}
		tr, err := bip.ListenUDP(bip.UDPConfig{Port: port, Interface: name, ReuseAddr: true})
		if err != nil {
			release()
			return nil, err
		}
		return heldPort{Transport: tr, release: release}, nil
	}
	return s
}

// heldPort is the server's socket, which gives the port back when it closes.
type heldPort struct {
	bip.Transport
	release func()
}

func (h heldPort) Close() error {
	err := h.Transport.Close()
	h.release()
	return err
}

// Version is the version of the config served (0 before the first).
func (s *Server) Version() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Version
}

// Local is the server's endpoint (zero before it started).
func (s *Server) Local() bip.Endpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil {
		return bip.Endpoint{}
	}
	return s.srv.Local()
}

// Close stops the device.
func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv != nil {
		_ = s.srv.Close()
		s.srv = nil
	}
	s.closeLink()
}

// closeLink ends the BACnet/SC node and hub function. Called with mu held.
func (s *Server) closeLink() {
	if s.link != nil {
		s.link.close()
		s.link = nil
	}
}

// Fail records an error for the status (and logs it the first time).
func (s *Server) Fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.stats.fail(msg) {
		s.logf("%s", msg)
	}
}

// identityOf is what a running server cannot change: its device's identity, its password, its BBMD and its datalink.
// A change of it starts the device again (its COV subscriptions end; clients subscribe again as BACnet clients do).
func identityOf(c Config) string {
	b, _ := json.Marshal([]any{c.Device, c.Password, c.BBMD, c.datalink(), c.SC})
	return string(b)
}

// Apply serves c: the first config starts the device, a new one changes its objects in place (an object whose row
// changed is made again, the rest keep their subscriptions and logs). A config that does not hold is not taken.
func (s *Server) Apply(c Config) error {
	if err := c.check(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srv == nil || identityOf(c) != s.identity {
		if err := s.start(c); err != nil {
			return err
		}
	} else {
		s.reconcile(c)
	}
	s.cfg, s.have = c, true
	return nil
}

func (s *Server) instance() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg.Device.Instance
}

// start makes the device and its server (the one running stops first). Called with mu held.
func (s *Server) start(c Config) error {
	if s.srv != nil {
		_ = s.srv.Close()
		s.srv = nil
	}
	s.closeLink()
	dev, err := object.NewDevice(object.DeviceConfig{
		Instance: c.Device.Instance, Name: c.Device.Name, VendorID: c.Device.VendorID, VendorName: vendorName, ModelName: modelName,
		FirmwareRevision: s.version, ApplicationSoftwareVersion: s.version, Description: c.Device.Description, Location: c.Device.Location,
	})
	if err != nil {
		return err
	}
	s.dev, s.points, s.byTag, s.others = dev, map[bacnet.ObjectIdentifier]*served{}, map[string][]*served{}, map[bacnet.ObjectIdentifier]string{}
	s.reconcile(c)
	var tr bip.Transport
	if c.datalink() == datalinkSC {
		link, err := openSC(*c.SC, s.iface, s.observe)
		if err != nil {
			return err
		}
		s.link, tr = link, link.node
	} else if tr, err = s.listen(); err != nil {
		return listenError{fmt.Errorf("cannot open UDP port %d%s: %w", s.port, map[bool]string{true: " on " + s.iface, false: ""}[s.iface != ""], err)}
	}
	overSC := s.link != nil
	s.overSC.Store(overSC)
	opts := []server.Option{
		server.WithTransport(counting{Transport: tr, stats: s.stats, overSC: overSC}),
		server.WithHooks(server.Hooks{BeforeWrite: s.beforeWrite, Reinitialize: s.reinitialize, TextMessage: s.textMessage, TimeSync: s.timeSync}),
		server.WithDiagnosticFunc(func(d server.Diagnostic) {
			if d.Kind == "callback" || d.Kind == "send" {
				s.Fail("%s", d.Message)
			}
		}),
	}
	if c.Password != "" {
		opts = append(opts, server.WithPassword(c.Password))
	}
	s.bb = nil
	if c.BBMD.Enabled {
		b, err := s.newBBMD(c.BBMD, tr.Local())
		if err != nil {
			_ = tr.Close()
			return err
		}
		s.bb = b
		opts = append(opts, server.WithBBMD(b))
	}
	srv, err := server.New(dev, opts...)
	if err != nil {
		_ = tr.Close()
		s.closeLink()
		return err
	}
	dev.Observe(func(ch object.Change) {
		if ch.Object.Type == bacnet.ObjectTypeNotificationClass && contains(ch.Properties, bacnet.PropertyRecipientList) {
			select {
			case s.recipients <- struct{}{}:
			default:
			}
		}
	})
	s.srv, s.identity = srv, identityOf(c)
	if err := srv.IAm(); err != nil && !overSC {
		s.Fail("I-Am not sent: %v", err)
	}
	return nil
}

// observe records what the BACnet/SC node and hub function refuse or fail with, for the status.
func (s *Server) observe(f sc.Fact) {
	if f.Err != nil && f.Kind != sc.FactClosed {
		s.Fail("BACnet/SC %s (%s): %v", f.Kind, f.Conn.URI+f.Conn.RemoteAddr, f.Err)
	}
}

// newBBMD is the server's BBMD: its own address is its interface's (the BDT starts with it), its peers the
// administrator's.
func (s *Server) newBBMD(c BBMD, local bip.Endpoint) (*bbmd.BBMD, error) {
	self, err := interfaceAddr(s.iface, local.Addr.Port())
	if err != nil {
		return nil, err
	}
	all := bvlc.IPv4Mask{255, 255, 255, 255}
	bdt := []bvlc.BDTEntry{{Endpoint: self, Mask: all}}
	for _, p := range c.Peers {
		e, err := peerOf(p)
		if err != nil {
			return nil, err
		}
		bdt = append(bdt, e)
	}
	return bbmd.New(bbmd.Config{Self: self, BDT: bdt, RejectRegistrations: !c.ForeignDevices})
}

// interfaceAddr is the server's address on its interface (interfaceOf), at port.
func interfaceAddr(iface string, port uint16) (bip.Endpoint, error) {
	if iface == "" {
		return bip.Endpoint{}, errors.New("a BBMD answers on one interface: none is set")
	}
	_, addr, err := interfaceOf(iface)
	if err != nil {
		return bip.Endpoint{}, err
	}
	return bip.NewEndpoint(netip.AddrPortFrom(addr, port)), nil
}

// interfaceOf is the interface a setting names, by its name or by one of its IPv4 addresses, and the IPv4 address the
// server is known by there ("" names every interface: no name, no address).
func interfaceOf(s string) (string, netip.Addr, error) {
	if s == "" {
		return "", netip.Addr{}, nil
	}
	want, byAddr := netip.ParseAddr(s)
	ifs, err := net.Interfaces()
	if err != nil {
		return "", netip.Addr{}, err
	}
	for _, ifi := range ifs {
		if byAddr != nil && ifi.Name != s {
			continue
		}
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil {
				continue
			}
			ip, _ := netip.AddrFromSlice(n.IP.To4())
			if byAddr == nil && ip != want {
				continue
			}
			return ifi.Name, ip, nil
		}
		if byAddr != nil {
			return "", netip.Addr{}, fmt.Errorf("interface %q has no IPv4 address", s)
		}
	}
	if byAddr == nil {
		return "", netip.Addr{}, fmt.Errorf("no interface has the address %s", s)
	}
	return "", netip.Addr{}, fmt.Errorf("no interface %q", s)
}

// peerOf is a BDT entry written ip[:port][/mask] (two-hop, 255.255.255.255, without a mask).
func peerOf(p string) (bvlc.BDTEntry, error) {
	host, mask, hasMask := strings.Cut(strings.TrimSpace(p), "/")
	if !strings.Contains(host, ":") {
		host += ":47808"
	}
	ap, err := netip.ParseAddrPort(host)
	if err != nil || !ap.Addr().Is4() {
		return bvlc.BDTEntry{}, fmt.Errorf("%q is not a BBMD peer (ip[:port][/mask])", p)
	}
	m := bvlc.IPv4Mask{255, 255, 255, 255}
	if hasMask {
		a, err := netip.ParseAddr(mask)
		if err != nil || !a.Is4() {
			return bvlc.BDTEntry{}, fmt.Errorf("%q is not a BBMD peer (ip[:port][/mask])", p)
		}
		m = bvlc.IPv4Mask(a.As4())
	}
	return bvlc.NewBDTEntry(bip.NewEndpoint(ap), m)
}

// entry is one object the config wants, with what makes it.
type entry struct {
	id   bacnet.ObjectIdentifier
	sig  string
	make func() (object.Object, error)
	row  *Point
}

func signature(v ...any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// reconcile makes the device's objects those of c: an object whose row changed (or that c does not have) is removed,
// a new or changed one added; the Notification Class first, then the points, their Trend Logs and the views. An object
// that cannot be made is left out (and is the status's last error). Called with mu held.
func (s *Server) reconcile(c Config) {
	var want []entry
	nc := bacnet.ObjectIdentifier{Type: bacnet.ObjectTypeNotificationClass, Instance: notificationClass}
	want = append(want, entry{id: nc, sig: signature(c.Notification), make: func() (object.Object, error) {
		dests := make([]object.Destination, 0, len(c.Notification.Recipients))
		for _, r := range c.Notification.Recipients {
			d, err := destinationOf(r)
			if err != nil {
				return nil, err
			}
			dests = append(dests, d)
		}
		p := c.Notification.Priorities
		return object.NewNotificationClass(object.NotificationClassConfig{Instance: notificationClass, Name: "Notification Class 1",
			Priority: &p, AckRequired: transitionsOf(c.Notification.AckRequired), Recipients: dests})
	}})
	var logs, views []entry
	for i := range c.Points {
		p := &c.Points[i]
		id := bacnet.ObjectIdentifier{Type: objectTypes[p.ObjectType].t, Instance: p.Instance}
		want = append(want, entry{id: id, sig: signature(p), row: p, make: func() (object.Object, error) { return newObject(*p) }})
		if t := p.TrendLog; t != nil {
			tid := bacnet.ObjectIdentifier{Type: bacnet.ObjectTypeTrendLog, Instance: t.Instance}
			logs = append(logs, entry{id: tid, sig: signature(t, id, p.Path), make: func() (object.Object, error) {
				src := id
				return object.NewTrendLog(object.TrendLogConfig{Instance: t.Instance, Name: p.Path + " (trend log)", BufferSize: t.BufferSize,
					Source: &src, SourceProperty: bacnet.PropertyPresentValue, LogInterval: time.Duration(t.Interval) * time.Second, Enable: true})
			}})
		}
	}
	if c.StructuredViews {
		for _, v := range viewsOf(c.Points) {
			v := v
			id := bacnet.ObjectIdentifier{Type: bacnet.ObjectTypeStructuredView, Instance: v.instance}
			views = append(views, entry{id: id, sig: signature(v.name, v.nodeType, v.subs, v.annotations), make: func() (object.Object, error) {
				return object.NewStructuredView(object.StructuredViewConfig{Instance: v.instance, Name: v.name, NodeType: v.nodeType,
					Subordinates: v.subs, Annotations: v.annotations, MaxSubordinates: max(256, len(v.subs))})
			}})
		}
	}
	want = append(append(want, logs...), views...)

	keep := map[bacnet.ObjectIdentifier]string{}
	for _, e := range want {
		keep[e.id] = e.sig
	}
	for id, sv := range s.points {
		if keep[id] != sv.sig {
			_ = s.dev.Remove(id)
			delete(s.points, id)
			s.byTag[sv.p.TagID] = slices.DeleteFunc(s.byTag[sv.p.TagID], func(x *served) bool { return x == sv })
			if len(s.byTag[sv.p.TagID]) == 0 {
				delete(s.byTag, sv.p.TagID)
			}
		}
	}
	for id, sig := range s.others {
		if keep[id] != sig {
			_ = s.dev.Remove(id)
			delete(s.others, id)
		}
	}
	var failed []string
	for _, e := range want {
		if _, ok := s.points[e.id]; ok {
			continue
		}
		if _, ok := s.others[e.id]; ok {
			continue
		}
		o, err := e.make()
		if err == nil {
			err = s.dev.Add(o)
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s,%d: %v", e.id.Type, e.id.Instance, err))
			continue
		}
		if e.row == nil {
			s.others[e.id] = e.sig
			continue
		}
		sv := &served{p: *e.row, obj: o.(valued), sig: e.sig}
		s.points[e.id] = sv
		s.byTag[e.row.TagID] = append(s.byTag[e.row.TagID], sv)
		s.show(sv)
	}
	if len(failed) > 0 {
		s.Fail("objects not served: %s", strings.Join(failed, "; "))
	}
}

// show sets an object from its tag's last value (no value yet, or core silent: a communication failure). Called with
// mu held.
func (s *Server) show(sv *served) {
	v, ok := s.values[sv.p.TagID]
	if !ok || s.stale {
		sv.obj.SetReliability(communicationFailure)
		return
	}
	if sv.seen != nil && sv.seen.Q == v.Q && fmt.Sprint(sv.seen.V) == fmt.Sprint(v.V) {
		return
	}
	sv.seen = &v
	rel := reliabilityOf(v.Q)
	if v.V != nil {
		pv, r := presentOf(sv.p, v.V)
		if r == reliable {
			if err := sv.obj.SetPresentValue(pv); err != nil {
				r = unreliableOther
			}
		}
		if rel == reliable {
			rel = r
		}
	} else if rel == reliable {
		rel = unreliableOther
	}
	sv.obj.SetReliability(rel)
}

// SetValues takes core's live values of the served tags: the objects of these tags show them; after core was away,
// every object shows its tag's value again.
func (s *Server) SetValues(vals []northbound.Value) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wasStale := s.stale
	s.stale = false
	for _, v := range vals {
		s.values[v.ID] = v
	}
	if wasStale {
		for _, sv := range s.points {
			sv.seen = nil
			s.show(sv)
		}
		return
	}
	for _, v := range vals {
		for _, sv := range s.byTag[v.ID] {
			s.show(sv)
		}
	}
}

// SetStale marks every object a communication failure: core is not answering, so no value is live.
func (s *Server) SetStale() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stale = true
	for _, sv := range s.points {
		sv.seen = nil
		sv.obj.SetReliability(communicationFailure)
	}
}

// ── what clients do ───────────────────────────────────────────────────────────────────────────────────────────────

// requesterText names who sent the request ctx is of, as the write audit shows it.
func (s *Server) requesterText(ctx context.Context) string {
	r, ok := server.RequesterOf(ctx)
	if !ok {
		return "unknown"
	}
	if r.Source != (bacnet.Address{}) {
		return fmt.Sprintf("network %d MAC %x via %s", r.Source.Network(), r.Source.MAC().Bytes(), r.Via)
	}
	return peerText(r.Endpoint, s.overSC.Load())
}

// beforeWrite lets a client write only a writable object's present value (and the Notification Class's recipients):
// the value goes through core's write path, and the object takes it only when core did. A commandable object writes
// the value its priority array ends with, and nothing when that does not change.
func (s *Server) beforeWrite(ctx context.Context, id bacnet.ObjectIdentifier, w object.Write) error {
	err := s.passWrite(ctx, id, w)
	if err != nil {
		s.stats.refuse()
	}
	return err
}

func (s *Server) passWrite(ctx context.Context, id bacnet.ObjectIdentifier, w object.Write) error {
	if id.Type == bacnet.ObjectTypeNotificationClass && w.Property.Identifier == bacnet.PropertyRecipientList {
		s.mu.Lock()
		s.recipientsBy = s.requesterText(ctx)
		s.mu.Unlock()
		return nil
	}
	s.mu.Lock()
	sv := s.points[id]
	s.mu.Unlock()
	if sv == nil || w.Property.Identifier != bacnet.PropertyPresentValue || !sv.p.Writable {
		return object.ErrWriteAccessDenied
	}
	if w.Property.ArrayIndex != nil {
		return object.ErrNotAnArray
	}
	target := w.Value
	if v, commandable, err := effective(ctx, sv.obj, w); err != nil {
		return err
	} else if commandable {
		if w.Value.Kind != bacnet.ValueNull {
			if _, err := tagValueOf(sv.p, w.Value); err != nil {
				return err
			}
		}
		if same(v, sv.obj.PresentValue()) {
			return nil
		}
		target = v
	}
	val, err := tagValueOf(sv.p, target)
	if err != nil {
		return err
	}
	return s.write(ctx, sv.p, val, s.requesterText(ctx))
}

// write is core's write path for a client's write: the BACnet error to answer when it refused.
func (s *Server) write(ctx context.Context, p Point, v any, client string) error {
	var out struct {
		OK         bool   `json:"ok"`
		ErrorClass uint16 `json:"errorClass"`
		ErrorCode  uint16 `json:"errorCode"`
		Error      string `json:"error"`
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeBudget)
	defer cancel()
	if err := s.core.Call(wctx, http.MethodPost, "/write", map[string]any{"tagId": p.TagID, "value": v, "client": client}, &out); err != nil {
		s.Fail("write of %s by %s not passed on: %v", p.Path, client, err)
		return object.Err(bacnet.ErrorClassDevice, bacnet.ErrorCodeOperationalProblem)
	}
	if out.OK {
		return nil
	}
	s.Fail("write of %s by %s refused: %s", p.Path, client, out.Error)
	if out.ErrorClass == 0 && out.ErrorCode == 0 {
		return object.Err(bacnet.ErrorClassDevice, bacnet.ErrorCodeOperationalProblem)
	}
	return object.Err(out.ErrorClass, out.ErrorCode)
}

var reinitializeNames = map[service.ReinitializedStateOfDevice]string{
	service.ReinitializedColdstart: "COLDSTART", service.ReinitializedWarmstart: "WARMSTART", service.ReinitializedActivateChanges: "ACTIVATE_CHANGES",
}

// reinitialize acknowledges COLDSTART, WARMSTART and ACTIVATE_CHANGES (the gateway's own configuration is core's: there
// is nothing to restart or activate) and logs who asked; it has no backup or restore procedure.
func (s *Server) reinitialize(ctx context.Context, st service.ReinitializedStateOfDevice) error {
	name, ok := reinitializeNames[st]
	if !ok {
		return object.Err(bacnet.ErrorClassServices, bacnet.ErrorCodeServiceRequestDenied)
	}
	s.logf("ReinitializeDevice %s from %s: acknowledged", name, s.requesterText(ctx))
	return nil
}

// timeSync notes a (UTC)TimeSynchronization for the status: the time it carried against the gateway's clock. A local
// time is read in the gateway's own zone.
func (s *Server) timeSync(t service.TimeSynchronization, utc bool) {
	now := time.Now()
	loc := time.Local
	if utc {
		loc = time.UTC
	}
	if t.Date.Year == 0xFF || t.Date.Month == 0 || t.Date.Month > 12 || t.Date.Day == 0 || t.Date.Day > 31 || t.Time.Hour > 23 || t.Time.Minute > 59 || t.Time.Second > 59 || t.Time.Hundredths > 99 {
		s.logf("time synchronization with an unspecified date or time: noted without an offset")
		s.stats.synced(TimeSync{At: now.UTC(), UTC: utc})
		return
	}
	sent := time.Date(1900+int(t.Date.Year), time.Month(t.Date.Month), int(t.Date.Day), int(t.Time.Hour), int(t.Time.Minute),
		int(t.Time.Second), int(t.Time.Hundredths)*int(10*time.Millisecond), loc)
	s.stats.synced(TimeSync{At: now.UTC(), UTC: utc, OffsetMs: sent.Sub(now).Milliseconds()})
}

// textMessage logs a text message sent to the device.
func (s *Server) textMessage(ctx context.Context, m service.TextMessage, confirmed bool) error {
	text, err := bacnet.CharacterString{Encoding: m.MessageEncoding, Value: m.Message}.Text()
	if err != nil {
		text = m.Message
	}
	urgent := map[bool]string{true: " (urgent)", false: ""}[m.MessagePriority == 1]
	s.logf("text message%s from device %d (%s): %s", urgent, m.TextMessageSourceDevice.Instance, s.requesterText(ctx), text)
	return nil
}

// recipientsNow is the Notification Class's Recipient_List as core keeps it, and who changed it; ok is false when it
// is the one the config has.
func (s *Server) recipientsNow(ctx context.Context) (list []Recipient, by string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dev == nil {
		return nil, "", false
	}
	o, found := s.dev.Object(bacnet.ObjectIdentifier{Type: bacnet.ObjectTypeNotificationClass, Instance: notificationClass})
	if !found {
		return nil, "", false
	}
	v, err := o.ReadProperty(ctx, bacnet.PropertyReference{Identifier: bacnet.PropertyRecipientList})
	if err != nil {
		return nil, "", false
	}
	dests, _, err := object.ParseDestinations(v.Elements)
	if err != nil {
		return nil, "", false
	}
	list = make([]Recipient, len(dests))
	for i, d := range dests {
		list[i] = recipientOf(d)
	}
	if signature(list) == signature(s.cfg.Notification.Recipients) {
		return nil, "", false
	}
	return list, s.recipientsBy, true
}

// Status is how the server is doing, for the Settings card.
func (s *Server) Status(ctx context.Context) Status {
	st := s.stats.view(recentClient)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dev != nil {
		if v, err := s.dev.ReadProperty(ctx, bacnet.PropertyReference{Identifier: bacnet.PropertyActiveCOVSubscriptions}); err == nil {
			for _, el := range v.Elements {
				// One issueConfirmedNotifications [2] per monitored property.
				if el.Context && el.TagNumber == 2 && el.Value.Kind == bacnet.ValueBoolean {
					st.COVSubscriptions++
				}
			}
		}
	}
	if s.bb != nil {
		st.ForeignDevices = len(s.bb.FDT())
	}
	if s.link != nil {
		st.SC = s.link.status()
	}
	for _, sv := range s.points {
		if r, ok := sv.obj.(object.EventReporter); ok {
			if info, ok := r.EventInfo(); ok && info.EventState != object.EventStateNormal {
				st.ActiveEvents++
			}
		}
	}
	return st
}

// Commanded is, by tag, the present value of each commandable object a client commands now (a slot of its priority
// array is set), as the tag takes it: where the tag's value was set back (a PLC's cold start), the command still
// stands and is written again.
func (s *Server) Commanded() map[string]any {
	s.mu.Lock()
	points := make([]*served, 0, len(s.points))
	for _, sv := range s.points {
		points = append(points, sv)
	}
	s.mu.Unlock()
	out := map[string]any{}
	for _, sv := range points {
		if !sv.p.Writable {
			continue
		}
		pa, err := sv.obj.ReadProperty(context.Background(), bacnet.PropertyReference{Identifier: bacnet.PropertyPriorityArray})
		if err != nil {
			continue
		}
		set := false
		for _, el := range pa.Elements {
			if el.Value.Kind != bacnet.ValueNull {
				set = true
				break
			}
		}
		if !set {
			continue
		}
		if v, err := tagValueOf(sv.p, sv.obj.PresentValue()); err == nil {
			out[sv.p.TagID] = v
		}
	}
	return out
}

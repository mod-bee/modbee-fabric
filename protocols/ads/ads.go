// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package ads is the gateway's driver for Beckhoff controllers over ADS (TwinCAT 2 and 3), on otfabric's go-ads. A
// point is
//   - a variable by its name in the PLC: MAIN.fSpeed, GVL.stMotor.fCurrent, an element MAIN.aValues[3], a whole array
//     (with a count, or as JSON), a whole structure as JSON;
//   - an index group and offset, 0x4040/8, read as the point's own type, for a PLC that has no symbols;
//   - @state, what the PLC does (Run, Stop), and @program, a short text that is another once the program was changed.
//
// Variables are read through handles, many to a request: the PLC finds a variable by its handle also after an online
// change moved it.
//
// A TwinCAT router answers only an AMS Net ID it has a route to. The connection can add that route itself, with a user
// of the controller; else it is added on the controller, and the error says for which Net ID. A controller that is read
// may ask this machine's ADS server at the same time, on the same connection (adsline).
package ads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/otfabric/go-ads/adscodec"
	"github.com/otfabric/go-ads/ams"
	"github.com/otfabric/go-ads/client"
	"github.com/otfabric/go-ads/connect"
	"github.com/otfabric/go-ads/discovery"

	"github.com/mod-bee/modbee-fabric/protocols/adsline"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

const (
	defaultPort    = 48898
	defaultAmsPort = 851
	defaultTimeout = 5 * time.Second
	// maxHandles: the most variables open on a line, over all its connections.
	maxHandles = 200000
)

// Config is an ADS connection's config bag (edge-contract FIELD_PROTOCOLS 'ads').
type Config struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// TargetAmsNetID is the controller's; blank: the controller is asked for it (UDP 48899).
	TargetAmsNetID string `json:"targetAmsNetId"`
	// TargetAmsPort is the PLC runtime's: 851 for the first of TwinCAT 3, 801 for TwinCAT 2.
	TargetAmsPort int `json:"targetAmsPort"`
	// SourceAmsNetID is this gateway's, which the controller needs a route to; blank: its IPv4 address with .1.1.
	SourceAmsNetID string `json:"sourceAmsNetId"`
	// RouteUser and RoutePassword are a user of the controller who may add the route, where it is missing.
	RouteUser     string `json:"routeUser"`
	RoutePassword string `json:"routePassword"`
	TimeoutMs     int    `json:"timeoutMs"`
}

func netID(whose, v string) (ams.NetID, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return ams.NetID{}, nil
	}
	id, err := ams.ParseNetID(v)
	if err != nil {
		return id, fmt.Errorf("%s is six numbers from 0 to 255 with dots, 5.80.201.232.1.1 (%q)", whose, v)
	}
	return id, nil
}

// target is a config, checked.
type target struct {
	where         string // host:port of the AMS router
	host          string
	remote, local ams.NetID
	amsPort       uint16
	user, pass    string
	timeout       time.Duration
}

func (c Config) target() (target, error) {
	t := target{host: strings.TrimSpace(c.Host), user: strings.TrimSpace(c.RouteUser), pass: c.RoutePassword, timeout: defaultTimeout}
	if t.host == "" {
		return t, errors.New("the controller's host is not set")
	}
	port, amsPort := c.Port, c.TargetAmsPort
	if port == 0 {
		port = defaultPort
	}
	if amsPort == 0 {
		amsPort = defaultAmsPort
	}
	if port < 1 || port > 65535 || amsPort < 1 || amsPort > 65535 {
		return t, errors.New("a port is 1 to 65535")
	}
	t.where, t.amsPort = net.JoinHostPort(t.host, strconv.Itoa(port)), uint16(amsPort)
	if c.TimeoutMs > 0 {
		t.timeout = time.Duration(c.TimeoutMs) * time.Millisecond
	}
	var err error
	if t.remote, err = netID("The controller's AMS Net ID", c.TargetAmsNetID); err != nil {
		return t, err
	}
	t.local, err = netID("The gateway's AMS Net ID", c.SourceAmsNetID)
	return t, err
}

// Protocol is the driver; its connections to one controller share one line to it (routers).
type Protocol struct{ routers *routers }

func New() *Protocol { return &Protocol{routers: &routers{all: map[string]*router{}}} }

func (*Protocol) Info() *pb.ProtocolInfo {
	return &pb.ProtocolInfo{Type: "ads", Label: "Beckhoff ADS (TwinCAT)", Operations: []string{"read", "write", "subscribe", "test", "browse", "discover"}}
}

func (*Protocol) Validate(it *pb.Item) (string, error) {
	p, err := parse(it)
	if err != nil {
		return "", err
	}
	if p.kind == atState || p.kind == atProgram {
		return strings.ToLower(p.name), nil
	}
	return p.name, nil
}

func (p *Protocol) Dial(ctx context.Context, configJSON string) (drv.Conn, error) {
	var cfg Config
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return nil, fmt.Errorf("the connection's settings: %w", err)
	}
	t, err := cfg.target()
	if err != nil {
		return nil, err
	}
	c, err := p.connect(ctx, t)
	if errors.Is(err, errNoSums) {
		c, err = p.connect(ctx, t) // by a line that asks for one variable at a time
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// connect takes the line to the controller and asks the PLC runtime what it does, and of which program it is.
func (p *Protocol) connect(ctx context.Context, t target) (*conn, error) {
	l, err := p.routers.take(ctx, t)
	if err != nil {
		return nil, err
	}
	addr := ams.Addr{NetID: l.id, Port: t.amsPort}
	out := &conn{line: l, dev: l.cl.Device(addr), addr: addr, t: t, routers: p.routers, handles: map[string]*handle{}}
	if _, err := out.dev.State(ctx); err != nil {
		if errors.Is(err, client.ErrTimeout) {
			p.routers.silent(ctx, l)
		}
		_ = out.Close()
		return nil, explain(err, t, l.id, l.cl.LocalAddr().NetID)
	}
	if err := out.open(ctx, []string{changeCount, changeStamp}); err != nil {
		_ = out.Close()
		return nil, err
	}
	return out, nil
}

// dial opens the line to a controller: asks for its Net ID where it is not given, and adds the route where it is
// missing and a user of the controller is given.
func dial(ctx context.Context, line drv.Dialer, t target, single bool) (*connect.Connection, error) {
	opts := []client.Option{client.WithRequestTimeout(t.timeout), client.WithLimits(client.Limits{Handles: maxHandles}),
		client.WithDialer(func(ctx context.Context, network, address string) (net.Conn, error) {
			c, err := line.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return adsline.Both(c), nil
		})}
	if t.local != (ams.NetID{}) {
		opts = append(opts, client.WithLocalAddr(ams.Addr{NetID: t.local, Port: 33000}))
	}
	if single {
		opts = append(opts, client.WithSingleRequests())
	}
	o := connect.Options{NetID: t.remote, Client: opts, Discovery: []discovery.Option{discovery.WithTimeout(t.timeout)}}
	if t.user != "" {
		o.Route = &discovery.Route{Name: "ModBee gateway", UserName: t.user, Password: t.pass}
		o.Discovery = append(o.Discovery, discovery.InsecureSendPasswordInClear())
	}
	c, err := connect.Dial(ctx, t.where, o)
	if err == nil {
		return c, nil
	}
	// A small controller has no system service to ask; its PLC may be there all the same.
	if noService(err) {
		id := t.remote
		if id == (ams.NetID{}) {
			if d, derr := discovery.Identify(ctx, t.host, o.Discovery...); derr == nil {
				id = d.Addr.NetID
			}
		}
		if id != (ams.NetID{}) {
			if cl, derr := client.Dial(ctx, t.where, opts...); derr == nil {
				return &connect.Connection{Client: cl, NetID: id}, nil
			}
		}
	}
	return nil, explain(err, t, t.remote, t.local)
}

// noService: the controller answered that it has none of what was asked for.
func noService(err error) bool {
	return errors.Is(err, adscodec.CodeTargetPortNotFound) || errors.Is(err, adscodec.CodeServiceNotSupported) || errors.Is(err, adscodec.CodeInvalidIndexGroup)
}

// explain words the failures a person can do something about.
func explain(err error, t target, remote, local ams.NetID) error {
	say := func(key string) error {
		v := map[string]string{"address": t.where, "host": t.host, "port": strconv.Itoa(int(t.amsPort)), "netId": "", "gateway": ""}
		if remote != (ams.NetID{}) {
			v["netId"] = remote.String()
		}
		if local == (ams.NetID{}) {
			local = ownNetID(t.where)
		}
		if local != (ams.NetID{}) {
			v["gateway"] = local.String()
		}
		return &drv.Problem{Key: key, Values: v, Err: err}
	}
	var at *connect.Error
	stage := connect.Stage(0)
	if errors.As(err, &at) {
		stage = at.Stage
	}
	switch {
	case errors.Is(err, client.ErrOtherDevice), errors.Is(err, adscodec.CodeTargetMachineNotFound):
		return say("ads-net-id")
	case errors.Is(err, adscodec.CodeTargetPortNotFound):
		return say("ads-port")
	case stage == connect.StageIdentify:
		return say("ads-ask")
	case stage == connect.StageRoute && (errors.Is(err, adscodec.CodeInvalidAccess) || errors.Is(err, discovery.ErrInvalidAnswer)):
		return say("ads-password")
	case stage == connect.StageRoute:
		return say("ads-add-route")
	case errors.Is(err, connect.ErrRouteMissing):
		return say("ads-route")
	}
	return err
}

// ownNetID is the Net ID this machine takes toward a controller when none is given: its address there with .1.1.
func ownNetID(where string) ams.NetID {
	c, err := net.Dial("udp4", where)
	if err != nil {
		return ams.NetID{}
	}
	defer func() { _ = c.Close() }()
	a, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok || a.IP.To4() == nil {
		return ams.NetID{}
	}
	ip := a.IP.To4()
	return ams.NetID{ip[0], ip[1], ip[2], ip[3], 1, 1}
}

// Identity: what the controller says it is, and what its PLC does.
func (c *conn) Identity(ctx context.Context) (string, error) {
	st, err := c.dev.State(ctx)
	if err != nil {
		return "", c.failure(err)
	}
	name, version := "TwinCAT PLC", ""
	if info, err := c.dev.Info(ctx); err == nil {
		if n := strings.TrimSpace(info.Name); n != "" {
			name = n
		}
		version = fmt.Sprintf("%d.%d.%d", info.Major, info.Minor, info.Build)
	} else if c.down(err) {
		return "", c.failure(err)
	}
	return drv.Identified(ctx, drv.Say("{plc} {version} at AMS {netId}, port {port} answered, {state}", "plc", name, "version", version,
		"netId", c.addr.NetID.String(), "port", c.addr.Port, "state", stateText(st.ADS))), nil
}

// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	iec "github.com/otfabric/go-iec61850"
	"github.com/otfabric/go-iec61850/scl"
	"github.com/otfabric/go-mms"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// sclDoc is an SCL file (one IED's or a substation's) and the IED and access point of it a connection is for.
type sclDoc struct {
	doc    *scl.SCL
	ied    string
	apName string
	ap     *scl.ConnectedAP // the access point's addresses in the file's communication section, when it has them
}

// sclMaxBytes: the largest SCL file a connection takes.
const sclMaxBytes = 64 << 20

func parseSCL(text string) (*scl.SCL, error) {
	res, err := scl.ParseBytes([]byte(text), scl.ParseOptions{MaxBytes: sclMaxBytes, AssumeSCLNamespace: true, MaxDiagnostics: 64})
	if err != nil {
		return nil, fmt.Errorf("the SCL file: %w", err)
	}
	if res.Document == nil {
		return nil, errors.New("the SCL file holds no document")
	}
	return res.Document, nil
}

// sclDoc: the connection's SCL file, its IED (the one named, else the only one) and access point (the one named, else
// the first with a server).
func (c Config) sclDoc() (*sclDoc, error) {
	if strings.TrimSpace(c.SCL) == "" {
		return nil, nil
	}
	doc, err := parseSCL(c.SCL)
	if err != nil {
		return nil, err
	}
	return pickIED(doc, strings.TrimSpace(c.SCLIED), strings.TrimSpace(c.SCLAccessPoint))
}

func pickIED(doc *scl.SCL, iedName, apName string) (*sclDoc, error) {
	var ied *scl.IED
	names := make([]string, len(doc.IEDs))
	for i := range doc.IEDs {
		names[i] = doc.IEDs[i].Name
		if doc.IEDs[i].Name == iedName {
			ied = &doc.IEDs[i]
		}
	}
	switch {
	case ied == nil && iedName == "" && len(doc.IEDs) == 1:
		ied = &doc.IEDs[0]
	case ied == nil && iedName == "":
		return nil, fmt.Errorf("the SCL file has %d IEDs (%s): name the one this connection reads", len(doc.IEDs), strings.Join(names, ", "))
	case ied == nil:
		return nil, fmt.Errorf("the SCL file has no IED %q (it has %s)", iedName, strings.Join(names, ", "))
	}
	d := &sclDoc{doc: doc, ied: ied.Name}
	for _, ap := range ied.AccessPoints {
		if (apName == "" && ap.Server != nil) || ap.Name == apName {
			d.apName = ap.Name
			break
		}
	}
	if d.apName == "" {
		return nil, fmt.Errorf("IED %s has no access point %q with a server", ied.Name, apName)
	}
	if doc.Communication != nil {
		for _, sn := range doc.Communication.SubNetworks {
			for i := range sn.ConnectedAPs {
				if cap := sn.ConnectedAPs[i]; cap.IEDName == d.ied && cap.APName == d.apName {
					d.ap = &sn.ConnectedAPs[i]
				}
			}
		}
	}
	return d, nil
}

// pAddress: one P element of an access point's address.
func pAddress(ps []scl.P, typ string) string {
	for _, p := range ps {
		if strings.EqualFold(p.Type, typ) {
			return strings.TrimSpace(p.Value)
		}
	}
	return ""
}

// offline is the IED's data model from its SCL file, served in the gateway's own process and browsed through the
// same client a live server is: Browse without a connection reads it.
type offline struct {
	srv *iec.Server
	cl  *iec.Client
}

func (d *sclDoc) open(ctx context.Context) (*offline, error) {
	model, err := iec.NewServerModelFromSCL(d.doc, d.ied, d.apName)
	if err != nil {
		return nil, fmt.Errorf("the data model of %s in the SCL file: %w", d.ied, err)
	}
	srv, err := iec.NewServer(model, iec.ServerOptions{})
	if err != nil {
		return nil, err
	}
	a, b := pipe()
	go func() { _ = srv.Serve(context.WithoutCancel(ctx), b) }()
	mc, err := mms.NewClient(ctx, a, mms.DialOptions{})
	if err != nil {
		srv.Close()
		return nil, err
	}
	cl, err := iec.NewClient(mc, iec.ClientOptions{Cache: iec.CacheLazy})
	if err != nil {
		srv.Close()
		return nil, err
	}
	return &offline{srv: srv, cl: cl}, nil
}

func (o *offline) close() {
	_ = o.cl.Abort(context.Background())
	o.srv.Close()
}

// pipe is an in-process connection between the offline model's server and its client.
func pipe() (mms.Transport, mms.Transport) {
	a, b := make(chan []byte, 16), make(chan []byte, 16)
	p := &pipeShared{done: make(chan struct{})}
	return &pipeEnd{in: a, out: b, p: p}, &pipeEnd{in: b, out: a, p: p}
}

type pipeShared struct {
	done chan struct{}
	once sync.Once
}

type pipeEnd struct {
	in, out chan []byte
	p       *pipeShared
}

var errPipeClosed = errors.New("the in-process model is closed")

func (e *pipeEnd) Send(ctx context.Context, b []byte) error {
	select {
	case e.out <- append([]byte(nil), b...):
		return nil
	case <-e.p.done:
		return errPipeClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *pipeEnd) Receive(ctx context.Context) ([]byte, error) {
	select {
	case b := <-e.in:
		return b, nil
	case <-e.p.done:
		return nil, errPipeClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *pipeEnd) Close() error {
	e.p.once.Do(func() { close(e.p.done) })
	return nil
}

// discoverSettings: what finding IEDs asks (edge-contract FIELD_PROTOCOLS 'iec-61850' discovery).
type discoverSettings struct {
	SCL string `json:"scl"`
}

// Discover lists the IEDs of an SCL file (an SCD, or one IED's ICD/CID) that have an MMS server, each as a
// connection's settings: its IP address and ISO addressing from the file's communication section, the file itself and
// the IED's name in it.
func (Protocol) Discover(ctx context.Context, req *pb.DiscoverRequest, send func(*pb.DiscoveredDevice) error) error {
	var s discoverSettings
	if err := json.Unmarshal([]byte(req.GetConfigJson()), &s); err != nil {
		return fmt.Errorf("the discovery settings: %w", err)
	}
	if strings.TrimSpace(s.SCL) == "" {
		return errors.New("IEC 61850 IEDs are found in an SCL file (an SCD of the substation, or an IED's ICD or CID): give one")
	}
	doc, err := parseSCL(s.SCL)
	if err != nil {
		return err
	}
	for _, ied := range doc.IEDs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		for _, ap := range ied.AccessPoints {
			if ap.Server == nil {
				continue
			}
			d, err := pickIED(doc, ied.Name, ap.Name)
			if err != nil {
				continue
			}
			cfg := map[string]any{"scl": s.SCL, "sclIed": ied.Name, "sclAccessPoint": ap.Name}
			via := drv.Say("SCL file")
			if d.ap != nil {
				if ip := pAddress(d.ap.Address, "IP"); ip != "" && ip != "0.0.0.0" {
					cfg["host"] = ip
				}
				if p := sclPort(d.ap); p != 0 {
					cfg["port"] = p
				}
				via = drv.Say("SCL file, subnetwork access point {accessPoint}", "accessPoint", ap.Name)
			}
			lds := make([]string, 0, len(ap.Server.LDevices))
			for _, ld := range ap.Server.LDevices {
				lds = append(lds, ld.Inst)
			}
			slices.Sort(lds)
			what := strings.TrimSpace(strings.Join([]string{ied.Manufacturer, ied.Type, ied.Desc}, " "))
			desc := drv.Say("Logical devices {devices}", "devices", strings.Join(lds, ", "))
			if what != "" {
				desc = drv.Say("{ied}; logical devices {devices}", "ied", what, "devices", strings.Join(lds, ", "))
			}
			raw, _ := json.Marshal(cfg)
			name := ied.Name
			if len(ied.AccessPoints) > 1 {
				name += " (" + ap.Name + ")"
			}
			if err := send(drv.Found(&pb.DiscoveredDevice{Name: name, ConfigJson: string(raw)}, desc, via)); err != nil {
				return err
			}
		}
	}
	return nil
}

// sclPort: the port an access point's address names, when it does (OSI-TSEL is not a port; the MMS port is 102).
func sclPort(ap *scl.ConnectedAP) int {
	if ap == nil {
		return 0
	}
	if p := pAddress(ap.Address, "Port"); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n < 65536 {
			return n
		}
	}
	return 0
}

// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// rtspRig is a camera without ONVIF: the address of its streams, less their paths.
func rtspRig(t *testing.T, o standin.Options, basic bool) (*rig, net.Listener) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	c := standin.New(o)
	go func() { _ = c.ServeRTSP(l, basic) }()
	return &rig{Camera: c, p: New(), cfg: map[string]any{"mode": "rtsp", "mainUrl": "rtsp://" + l.Addr().String() + "/main", "user": o.User, "password": o.Password, "timeoutMs": 1000}}, l
}

func TestACameraWithoutONVIF(t *testing.T) {
	for name, c := range map[string]struct {
		o     standin.Options
		basic bool
	}{"digest": {standin.Options{User: testUser, Password: testPassword}, false}, "sha-256": {standin.Options{User: testUser, Password: testPassword, Algorithm: "SHA-256"}, false},
		"basic": {standin.Options{User: testUser, Password: testPassword}, true}, "open": {standin.Options{}, false}} {
		t.Run(name, func(t *testing.T) {
			r, l := rtspRig(t, c.o, c.basic)
			k := r.dial(t, "smallUrl", "rtsp://"+l.Addr().String()+"/small")
			if v := read(t, k, "online"); !v.GetB() {
				t.Errorf("online %v", v)
			}
			if v := read(t, k, "stream/main"); v.GetS() != "rtsp://"+l.Addr().String()+"/main" {
				t.Errorf("main %v", v)
			}
			if v := read(t, k, "stream/small"); v.GetS() != "rtsp://"+l.Addr().String()+"/small" {
				t.Errorf("small %v", v)
			}
			for _, a := range []string{"motion", "snapshot", "info/model", "ptz/pan", "output/1", "event/X"} {
				if v := read(t, k, a); v.GetQuality() == drv.QualityGood {
					t.Errorf("%s reads %v", a, v)
				}
			}
			if e := write(t, k, "ptz/stop", true); !strings.Contains(e, "takes no commands") {
				t.Errorf("a command: %q", e)
			}
			if n := browse(t, k, ""); len(n) != 2 || len(browse(t, k, "stream")) != 2 {
				t.Errorf("browsed %v", n)
			}
			if id, err := k.Identity(t.Context()); err != nil || !strings.Contains(id, "answered") {
				t.Errorf("%q %v", id, err)
			}
			if s := r.State(); s.Wrong != 0 {
				t.Errorf("%d wrong sign-ins", s.Wrong)
			}
		})
	}
}

func TestRTSPTroubles(t *testing.T) {
	r, l := rtspRig(t, standin.Options{User: testUser, Password: testPassword}, false)
	for _, c := range []struct {
		key, want string
		more      []any
	}{
		{problemSignIn, "refused the user or the password", []any{"password", "s3cretx"}},
		{problemWaiting, "waits 5 minutes", []any{"password", "s3cretx"}},
		{problemNeedsUser, "asks for a sign-in", []any{"user", "", "password", ""}},
		{"", "no stream at this address", []any{"mainUrl", "rtsp://" + l.Addr().String() + "/other"}},
	} {
		err := r.refused(t, c.more...)
		if key, _ := drv.Explain(err); key != c.key || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q %v, want %q", key, err, c.want)
		}
	}
	if s := r.State(); s.Wrong != 1 {
		t.Errorf("%d wrong sign-ins", s.Wrong)
	}
	// Something else listens there, or nothing does, or it never speaks.
	web := newRig(t, standin.Options{})
	if err := r.refused(t, "mainUrl", "rtsp://"+web.srv.Listener.Addr().String()+"/main"); !strings.Contains(err.Error(), "does not speak RTSP") {
		t.Error(err)
	}
	mute, _ := net.Listen("tcp", "127.0.0.1:0")
	defer func() { _ = mute.Close() }()
	began := time.Now()
	if key, _ := drv.Explain(r.refused(t, "mainUrl", "rtsp://"+mute.Addr().String()+"/main", "timeoutMs", 500)); key != "timeout" || time.Since(began) > 2*time.Second {
		t.Errorf("a silent camera: %q after %s", key, time.Since(began))
	}
	_ = l.Close()
	if err := r.refused(t); !strings.Contains(err.Error(), "nothing listens") {
		t.Error(err)
	}
}

// Streams over TLS from a camera with a certificate it signed itself.
func TestRTSPOverTLS(t *testing.T) {
	made := httptest.NewTLSServer(http.NotFoundHandler()) // for its certificate alone
	defer made.Close()
	mine := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: made.Certificate().Raw}))
	for name, basic := range map[string]bool{"digest": false, "basic": true} {
		t.Run(name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			c := standin.New(standin.Options{User: testUser, Password: testPassword})
			secure := tls.NewListener(l, &tls.Config{Certificates: made.TLS.Certificates, MinVersion: tls.VersionTLS12})
			defer func() { _ = secure.Close() }()
			go func() { _ = c.ServeRTSP(secure, basic) }()
			_, port, _ := net.SplitHostPort(l.Addr().String())
			main := "rtsps://localhost:" + port + "/main" // a name the certificate does not have
			r := &rig{Camera: c, p: New(), cfg: map[string]any{"mode": "rtsp", "mainUrl": main, "user": testUser, "password": testPassword, "timeoutMs": 1000}}
			for _, pem := range []string{"", otherCertificate(t)} {
				if err := r.refused(t, "caPem", pem); err != nil {
					if key, _ := drv.Explain(err); key != "certificate" {
						t.Errorf("%q %v", key, err)
					}
				}
			}
			if s := c.State(); s.SignedIn+s.Wrong != 0 {
				t.Error("signed in over a connection that is not trusted")
			}
			k := r.dial(t, "caPem", mine)
			w := subscribe(t, k, "online", "stream/main")
			eventually(t, "online", w.is("online", true))
			if v := read(t, k, "stream/main"); v.GetS() != main {
				t.Errorf("main %v", v)
			}
			if s := c.State(); s.SignedIn != 1 || s.Wrong != 0 {
				t.Errorf("signed in %d times, refused %d", s.SignedIn, s.Wrong)
			}
			_ = secure.Close()
			select {
			case <-k.Failed():
			case <-time.After(5 * time.Second):
				t.Fatal("the connection goes on")
			}
		})
	}
}

// A connection by RTSP address signs in when it is made and not after: a password changed since is refused once, by the
// next dial.
func TestAnRTSPPasswordChanged(t *testing.T) {
	r, _ := rtspRig(t, standin.Options{User: testUser, Password: testPassword}, false)
	c := r.dial(t)
	r.Change(func(o *standin.Options) { o.Password = "another" })
	for range 3 {
		if err := c.cfg.rtspAlive(context.Background(), c.cfg.MainURL); err != nil {
			t.Error(err)
		}
	}
	if n := r.State().Wrong; n != 0 {
		t.Errorf("%d refused sign-ins while connected", n)
	}
	for range 3 {
		_ = r.refused(t)
	}
	if n := r.State().Wrong; n != 1 {
		t.Errorf("%d refused sign-ins", n)
	}
}

func TestARTSPCameraGone(t *testing.T) {
	r, l := rtspRig(t, standin.Options{}, false)
	c := r.dial(t)
	w := subscribe(t, c, "online", "stream/main")
	eventually(t, "online", w.is("online", true))
	_ = l.Close()
	select {
	case <-c.Failed():
	case <-time.After(5 * time.Second):
		t.Fatal("the connection goes on")
	}
	if !w.is("online", false)() {
		t.Errorf("online %v", w.last("online"))
	}
}

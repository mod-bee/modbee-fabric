// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mod-bee/modbee-fabric/protocols/camera/standin"
	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

func TestSettingsSayWhatTheyLack(t *testing.T) {
	for _, c := range []struct{ json, want string }{
		{`{}`, "host is not set"},
		{`{"host":"http://192.168.1.64/"}`, "alone"},
		{`{"host":"192.168.1.64:8080"}`, "port has a setting of its own"},
		{`{"host":"cam","port":70000}`, "not a port"},
		{`{"host":"cam","password":"s3cret"}`, "needs its user"},
		{`{"host":"cam","mode":"web"}`, "not a way to reach a camera"},
		{`{"host":"cam","caPem":"no"}`, "PEM"},
		{`{"mode":"rtsp"}`, "needs the address of its stream"},
		{`{"mode":"rtsp","mainUrl":"http://cam/x"}`, "not an RTSP address"},
		{`{"mode":"rtsp","mainUrl":"rtsp://u:s3cret@cam/x"}`, "holds a sign-in"},
		{`{"mode":"rtsp","mainUrl":"rtsp://cam/x","smallUrl":"rtsp://u:s3cret@cam/%zz"}`, "small stream's address"},
		{`{"host":1}`, "settings"},
	} {
		_, err := New().Dial(t.Context(), c.json)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.json, err, c.want)
			continue
		}
		noSecret(t, err.Error())
	}
	c, err := parseConfig(`{"host":" [fe80::1] ","https":true}`)
	if err != nil || c.Port != 443 || c.device().String() != "https://[fe80::1]:443/onvif/device_service" || c.timeout() != 5*time.Second {
		t.Errorf("defaults: %+v %v %s", c, err, c.device())
	}
}

// The example of the ONVIF Application Programmer's Guide.
func TestThePasswordDigestIsTheStandards(t *testing.T) {
	nonce, _ := base64.StdEncoding.DecodeString("LKqI6G/AikKCQrN0zqZFlg==")
	at, _ := time.Parse(time.RFC3339, "2010-09-16T07:50:45Z")
	// The guide's time has no fraction, which the token always writes: the digest over the guide's own text is checked
	// by the same code with the token's text.
	token := userToken("username", "userpassword", nonce, at)
	if !strings.Contains(token, "2010-09-16T07:50:45.000Z") || !strings.Contains(token, "LKqI6G/AikKCQrN0zqZFlg==") {
		t.Fatal(token)
	}
	if got := passwordDigest(nonce, "2010-09-16T07:50:45Z", "userpassword"); got != "tuOSpGlFlIXsozq4HFNeeGeFLEI=" {
		t.Errorf("digest %s", got)
	}
}

// The examples of RFC 2617 (3.5) and RFC 7616 (3.9.1).
func TestTheHTTPDigestIsTheStandards(t *testing.T) {
	c, basic := challengeOf([]string{`Basic realm="x", Digest realm="testrealm@host.com", qop="auth,auth-int", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093", opaque="5ccc069c403ebaf9f0171e9517f40e41"`})
	if c == nil || !basic || !c.qop {
		t.Fatalf("challenge %+v %v", c, basic)
	}
	if h := c.header("Mufasa", "Circle Of Life", "GET", "/dir/index.html", "0a4f113b", 1); !strings.Contains(h, `response="6629fae49393a05397450978507c4ef1"`) {
		t.Error(h)
	}
	both := []string{`Digest realm="http-auth@example.org", qop="auth, auth-int", algorithm=MD5, nonce="7ypf/xlj9XXwfDPEoM4URrv/xwf94BcCAzFZH4GiTo0v", opaque="FQhe/qaU925kfnzjCev0ciny7QMkPqMAFRtzCUYo5tdS"`,
		`Digest realm="http-auth@example.org", qop="auth, auth-int", algorithm=SHA-256, nonce="7ypf/xlj9XXwfDPEoM4URrv/xwf94BcCAzFZH4GiTo0v", opaque="FQhe/qaU925kfnzjCev0ciny7QMkPqMAFRtzCUYo5tdS"`}
	c, _ = challengeOf(both)
	if h := c.header("Mufasa", "Circle of Life", "GET", "/dir/index.html", "f2/wE4q74E6zIJEtWaHKaf5wv/H5QzzpXusqGemxURZJ", 1); !strings.Contains(h, "753927fa0e85d155564e2e272a28d1802ca10daf4496794697cf8db5856cb6c1") {
		t.Error(h)
	}
	for _, bad := range []string{"", "Digest", `Digest realm="a"`, `Digest nonce="a", algorithm=SHA-512`, `Digest nonce="a", qop="auth-int"`, `Digest nonce="unended`, `="",,=`, "Negotiate"} {
		if c, _ := challengeOf([]string{bad}); c != nil && bad != `Digest nonce="unended` {
			t.Errorf("%q: %+v", bad, c)
		}
	}
}

func TestEverySignInOfACamera(t *testing.T) {
	for name, o := range map[string]standin.Options{
		"digest":            {SignIn: "digest"},
		"digest sha-256":    {SignIn: "digest", Algorithm: "SHA-256"},
		"one use nonces":    {SignIn: "digest", OneUseNonce: true},
		"token":             {SignIn: "token"},
		"both":              {SignIn: "both"},
		"open":              {SignIn: "none"},
		"clock behind":      {SignIn: "token", ClockOff: -3 * time.Hour},
		"clock ahead":       {SignIn: "token", ClockOff: 400 * 24 * time.Hour},
		"clock not told":    {SignIn: "token", HideClock: true},
		"clock told wrong":  {SignIn: "token", ClockOff: 2 * time.Hour, TrueClock: true},
		"media only":        {OldMedia: true},
		"another address":   {WrongHost: "10.9.8.7:80"},
		"digest, far clock": {SignIn: "digest", ClockOff: -3 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, o)
			c := r.dial(t)
			host := r.cfg["host"].(string)
			for address, want := range map[string]any{"online": true, "info/maker": "Standin", "info/model": "Two Eyes", "info/firmware": "1.2.3", "info/serial": "SN-0001",
				"stream/main": "rtsp://" + host + ":554/main", "stream/small": "rtsp://" + host + ":554/small", "stream/profile/P_still": "rtsp://" + host + ":554/still",
				"snapshot": r.srv.URL + "/snapshot?profile=P_main", "motion": false, "ptz/pan": 0.0, "ptz/moving": false, "output/R1": false} {
				if v := read(t, c, address); v.GetQuality() != drv.QualityGood || !drv.SameValue(v, drv.ToValue(1, want, 0)) {
					t.Errorf("%s = %v, want %v", address, v, want)
				}
			}
			s := r.State()
			if tries := map[string]int{"clock told wrong": 1}[name]; s.Wrong != tries {
				t.Errorf("%d wrong sign-ins, want %d", s.Wrong, tries)
			}
			if len(s.Problems) > 0 {
				t.Errorf("requests: %v", s.Problems)
			}
		})
	}
}

func TestAWrongPasswordIsSaidAndNotRepeated(t *testing.T) {
	for _, sign := range []string{"digest", "token", "both"} {
		t.Run(sign, func(t *testing.T) {
			r := newRig(t, standin.Options{SignIn: sign, LockAfter: 3})
			now := time.Now()
			r.p.kept.now = func() time.Time { return now }
			err := r.refused(t, "password", testPassword+"x")
			if !strings.Contains(err.Error(), "refused the user or the password") {
				t.Fatal(err)
			}
			if key, values := drv.Explain(err); key != problemSignIn || values["address"] == "" {
				t.Errorf("key %q %v", key, values)
			}
			wrong := r.State().Wrong
			for range 20 {
				err = r.refused(t, "password", testPassword+"x")
			}
			if key, v := drv.Explain(err); key != problemWaiting || v["minutes"] != "5" || r.State().Wrong != wrong {
				t.Errorf("%v (%s %v): %d wrong sign-ins, %d before", err, key, v, r.State().Wrong, wrong)
			}
			// The right password is tried at once, and the wrong one after its time.
			_ = r.dial(t).Close()
			now = now.Add(5*time.Minute + time.Second)
			r.refused(t, "password", testPassword+"x")
			if s := r.State(); s.Wrong != wrong+1 || s.Wrong > 3 {
				t.Errorf("%d wrong sign-ins after the wait, %d before", s.Wrong, wrong)
			}
		})
	}
}

func TestTheWaitsGrow(t *testing.T) {
	s := newSignIns()
	now := time.Now()
	s.now = func() time.Time { return now }
	k := s.key("cam:80", "u", "p")
	for i, want := range []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, time.Hour} {
		s.refuse(k, errors.New("no"), false)
		if _, left := s.held(k); left != want {
			t.Errorf("wait %d is %s, want %s", i, left, want)
		}
	}
	if _, left := s.held(s.key("cam:80", "u", "q")); left != 0 {
		t.Error("another password waits")
	}
	s.accept(k, way{})
	s.refuse(k, errors.New("no"), true)
	if _, left := s.held(k); left != lockedWait {
		t.Errorf("a locked account waits %s", left)
	}
	for i := range maxRefused + 10 {
		s.refuse(s.key("cam", strconv.Itoa(i), ""), errors.New("no"), false)
	}
	if len(s.kept) > maxRefused {
		t.Errorf("%d sign-ins kept", len(s.kept))
	}
}

func TestEachTroubleHasItsOwnWords(t *testing.T) {
	for _, c := range []struct {
		name, key, want string
		o               standin.Options
		more            []any
	}{
		{"no sign-in given", problemNeedsUser, "asks for a sign-in", standin.Options{}, []any{"user", "", "password", ""}},
		{"locked", problemLocked, "locked this account", standin.Options{LockAfter: 1, SignIn: "token"}, []any{"password", "x"}},
		{"clock", problemClock, "off by 2 hours", standin.Options{SignIn: "token", SayTime: true, ClockOff: 2 * time.Hour, TrueClock: true}, []any{"password", testPassword, "x", "clock"}},
		{"no ONVIF", problemNoONVIF, "ONVIF switched off", standin.Options{NoONVIF: true}, nil},
		{"garbage", problemNoONVIF, "not ONVIF", standin.Options{Garbage: true}, nil},
		{"slow", "timeout", "did not answer within", standin.Options{Delay: 3 * time.Second}, []any{"timeoutMs", 500}},
		{"no such profile", "", `no media profile "P9": it has P_small 640 x 360`, standin.Options{}, []any{"mainProfile", "P9"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, c.o)
			if c.name == "locked" {
				_, _ = r.p.Dial(t.Context(), r.settings("user", "other", "password", "x"))
			}
			if c.name == "clock" {
				// Neither clock is right for it.
				r.Change(func(o *standin.Options) { o.TrueClock, o.HideClock = true, false })
				r.p.kept.refuse(r.p.kept.key(r.srv.Listener.Addr().String(), testUser, testPassword), errors.New("before"), false)
				later := time.Now().Add(time.Hour)
				r.p.kept.now = func() time.Time { return later }
			}
			err := r.refused(t, c.more...)
			if key, _ := drv.Explain(err); key != c.key || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%q: %v", key, err)
			}
		})
	}
	t.Run("nothing listens", func(t *testing.T) {
		r := newRig(t, standin.Options{})
		r.srv.Close()
		err := r.refused(t)
		if key, _ := drv.Explain(err); key != "refused" || !strings.Contains(err.Error(), "nothing listens") {
			t.Errorf("%q: %v", key, err)
		}
	})
	t.Run("a longer answer than any", func(t *testing.T) {
		r := newRig(t, standin.Options{Huge: true})
		if err := r.refused(t); len(err.Error()) > 1000 {
			t.Errorf("%d characters", len(err.Error()))
		}
	})
}

// A camera that sends the gateway elsewhere is not followed: the sign-in stays here.
func TestARedirectIsNotFollowed(t *testing.T) {
	asked := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked++ }))
	defer other.Close()
	to := other.URL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, to, http.StatusTemporaryRedirect) }))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	cfg := `{"host":"` + host + `","port":` + port + `,"user":"u","password":"s3cret"}`
	_, err := New().Dial(t.Context(), cfg)
	if key, _ := drv.Explain(err); key != problemNoONVIF || asked != 0 {
		t.Errorf("%v, asked %d times", err, asked)
	}
	to = "https://" + srv.Listener.Addr().String() + "/onvif/device_service"
	_, err = New().Dial(t.Context(), cfg)
	if key, _ := drv.Explain(err); key != problemHTTPS || !strings.Contains(err.Error(), "HTTPS") {
		t.Errorf("%v", err)
	}
}

func TestACertificateIsChecked(t *testing.T) {
	c := standin.New(standin.Options{User: testUser, Password: testPassword})
	srv := httptest.NewTLSServer(c)
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	mine := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	r := &rig{Camera: c, srv: srv, p: New(), cfg: map[string]any{"host": host, "port": n, "https": true, "user": testUser, "password": testPassword}}
	err := r.refused(t)
	if key, _ := drv.Explain(err); key != "certificate" || !strings.Contains(err.Error(), "add the camera's certificate") {
		t.Errorf("%q %v", key, err)
	}
	if c.State().Calls["GetDeviceInformation"] != 0 {
		t.Error("asked over a connection that is not trusted")
	}
	// Its own certificate is enough, whatever name it is for ("localhost" is not in it).
	k := r.dial(t, "host", "localhost", "caPem", mine)
	if v := read(t, k, "snapshot"); !strings.HasPrefix(v.GetS(), "https://localhost:"+port+"/") {
		t.Errorf("snapshot %v", v)
	}
	// Another certificate is not.
	if key, _ := drv.Explain(r.refused(t, "caPem", otherCertificate(t))); key != "certificate" {
		t.Errorf("another certificate: %q", key)
	}
}

func TestAnAddressIsPlacedWhereTheCameraIsReached(t *testing.T) {
	cfg, _ := parseConfig(`{"host":"203.0.113.5","port":8080,"user":"admin","password":"s3cret"}`)
	c, err := newClient(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	c.inner, _ = c.device.Parse("http://192.168.1.10/onvif/device_service")
	for in, want := range map[string]string{
		"http://192.168.1.10/onvif/media":        "http://203.0.113.5:8080/onvif/media",
		"http://192.168.1.10:80/onvif/x?id=1":    "http://203.0.113.5:8080/onvif/x?id=1",
		"http://u:p@192.168.1.10:9000/snap":      "http://203.0.113.5:9000/snap",
		"https://192.168.1.10/onvif/media":       "http://203.0.113.5:8080/onvif/media",
		"rtsp://192.168.1.10:554/main":           "rtsp://203.0.113.5:554/main",
		"rtsp://u:p@192.168.1.10/main":           "rtsp://203.0.113.5/main",
		"rtsp://192.168.1.10/a?password=s3cret&": "rtsp://203.0.113.5/a?password={password}&",
		"nothing":                                "",
	} {
		if got := c.shown(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
	if c.place("ftp://x/") != nil || c.place("") != nil {
		t.Error("placed what is no HTTP address")
	}
}

func TestTheMainAndTheSmallPicture(t *testing.T) {
	list := []profile{{token: "a", encoding: "H264", width: 640, height: 360, source: "1"}, {token: "b", encoding: "H265", width: 1920, height: 1080, source: "1"},
		{token: "c", encoding: "JPEG", width: 4000, height: 3000, source: "1"}, {token: "d", encoding: "H264", width: 320, height: 200, source: "2"}}
	main, _ := choose(list, "", false, nil)
	small, _ := choose(list, "", true, main)
	if main.token != "b" || small.token != "a" {
		t.Errorf("main %s, small %s", main.token, small.token)
	}
	if p, _ := choose(list, "c", false, nil); p.token != "c" {
		t.Error("the profile named is not taken")
	}
	bare := []profile{{token: "x"}, {token: "y"}}
	main, _ = choose(bare, "", false, nil)
	small, _ = choose(bare, "", true, main)
	if main.token != "x" || small.token != "y" {
		t.Errorf("without sizes: main %s, small %s", main.token, small.token)
	}
	if p, err := choose(nil, "", false, nil); p != nil || err != nil {
		t.Error("a camera without profiles")
	}
}

func TestThePasswordInAnAddressIsNotShown(t *testing.T) {
	r := newRig(t, standin.Options{PasswordInAddress: true, User: "admin", Password: "s3cret-77"})
	c := r.dial(t)
	if got := read(t, c, "stream/main").GetS(); got != "rtsp://127.0.0.1:554/main?user=admin&password={password}" {
		t.Errorf("stream %s", got)
	}
}

// A camera that writes a hash of the password: how it is made stands there, with the realm once the camera told it.
func TestAHashOfThePasswordIsNotShown(t *testing.T) {
	// md5 of admin:s3cret-77 and of admin:a camera, that is not there:s3cret-77
	r := newRig(t, standin.Options{SignIn: "digest", User: "admin", Password: "s3cret-77", AddressEnd: "?a=ae60de1ab90edef2d4da8186051fdb91&b=29e0ad6573b5f81193ccddac34a2c892"})
	c := r.dial(t)
	want := "rtsp://127.0.0.1:554/main?a={md5:user:password}&b={md5:user:realm=a%20camera%2C%20that%20is%20not%20there:password}"
	if got := read(t, c, "stream/main").GetS(); got != want {
		t.Errorf("stream %s", got)
	}
}

func TestIdentity(t *testing.T) {
	r := newRig(t, standin.Options{ClockOff: 3 * time.Hour})
	id, err := r.dial(t).Identity(t.Context())
	if err != nil || !strings.HasPrefix(id, "Standin Two Eyes; firmware 1.2.3; its clock is off by") {
		t.Errorf("%q %v", id, err)
	}
}

func TestTheHostTestsWithWords(t *testing.T) {
	r := newRig(t, standin.Options{})
	h := drv.NewHost("t", "0", r.p)
	res, err := h.Test(t.Context(), &pb.ConnectionSpec{Type: "camera", ConfigJson: r.settings()})
	if err != nil || !res.GetOk() || len(res.GetIdentityWords()) != 2 {
		t.Errorf("%v %v", res, err)
	}
	res, err = h.Test(t.Context(), &pb.ConnectionSpec{Type: "camera", ConfigJson: r.settings("password", "s3cretX")})
	if err != nil || res.GetOk() || res.GetErrorKey() != problemSignIn {
		t.Errorf("%v %v", res, err)
	}
	js, _ := json.Marshal(res)
	noSecret(t, string(js))
}

// otherCertificate is a self-signed certificate of nobody's.
func otherCertificate(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

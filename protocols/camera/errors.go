// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package camera

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// The keys the gateway words a camera's problems by (drv.Problem); each error says the same in English.
const (
	problemSignIn    = "camera-sign-in"        // the user or the password is refused
	problemNeedsUser = "camera-sign-in-needed" // no user is set and the camera asks for one
	problemWaiting   = "camera-waiting"        // a refused sign-in is not tried again yet
	problemLocked    = "camera-locked"         // the camera locked the account
	problemClock     = "camera-clock"          // the camera refuses the sign-in's time
	problemNoONVIF   = "camera-no-onvif"       // something answers, but not ONVIF
	problemHTTPS     = "camera-https"          // the camera sends plain HTTP on to HTTPS
	problemRange     = "camera-range"          // a search's range has more addresses than one search asks (count, most)
	problemCut       = "camera-search-cut"     // a search ended before its whole range was asked, and found nothing (done, all)
)

// problem is an error the gateway words by its key, with the camera's address among its values.
func problem(key, address, text string, nameValues ...string) error {
	v := map[string]string{}
	if address != "" {
		v["address"] = address
	}
	for i := 0; i+1 < len(nameValues); i += 2 {
		v[nameValues[i]] = nameValues[i+1]
	}
	return &drv.Problem{Key: key, Values: v, Err: errors.New(text)}
}

// fault is the camera's refusal of one request (a SOAP fault): the camera answers, the request is not served.
type fault struct {
	op     string   // the operation asked for
	codes  []string // the fault's code and subcodes by local name (Sender, InvalidArgVal, NoProfile)
	reason string
	detail *node
}

func (f *fault) Error() string {
	why := f.reason
	if why == "" {
		why = strings.Join(f.codes, ", ")
	}
	if why == "" {
		why = "it gave no reason"
	}
	return fmt.Sprintf("the camera refused %s: %s", f.op, why)
}

// has says whether one of the fault's codes is one of these.
func (f *fault) has(codes ...string) bool {
	for _, c := range f.codes {
		for _, w := range codes {
			if strings.EqualFold(c, w) {
				return true
			}
		}
	}
	return false
}

// notServed: the camera does not do this operation.
func (f *fault) notServed() bool {
	return f.has("ActionNotSupported", "NoSuchService", "OptionalActionNotImplemented", "ActionNotSupportedFault")
}

// refusal is a request the camera did not take for its sign-in: refused, or none given. It says nothing of whether
// the sign-in is wrong or the user lacks the right for this one operation.
type refusal struct {
	op     string
	reason string
	digest *challenge // the Digest sign-in the camera asks for
	locked bool       // the camera says the account is locked
	clock  bool       // the camera says the request's time is wrong
}

func (r *refusal) Error() string {
	return fmt.Sprintf("the camera's user may not do this (%s): give the account more rights on the camera's own page (operator, for turning it and switching its outputs)", r.op)
}

// notONVIF: something answered that is no ONVIF service.
type notONVIF struct {
	status int
	long   bool // longer than any answer of a camera's
}

func (e *notONVIF) Error() string {
	if e.long {
		return fmt.Sprintf("the answer was longer than %d MB, which no ONVIF answer is", maxAnswer>>20)
	}
	if e.status != 0 && e.status != 200 {
		return fmt.Sprintf("the answer was no ONVIF answer (HTTP %d)", e.status)
	}
	return "the answer was no ONVIF answer"
}

// answered: the camera answered the request, whatever it said; other errors are the network's.
func answered(err error) bool {
	var f *fault
	var r *refusal
	var n *notONVIF
	return errors.As(err, &f) || errors.As(err, &r) || errors.As(err, &n)
}

// silence is the error of a request that got no answer: the network's, or the camera gone.
type silence struct{ err error }

func (s *silence) Error() string { return s.err.Error() }
func (s *silence) Unwrap() error { return s.err }

// reach words a request that got no answer, as a *silence unless the caller itself gave up. The URL a client puts in
// its error is left out: it says nothing the address does not.
func reach(address string, timeout time.Duration, err error) error {
	if err = worded(address, timeout, err); errors.Is(err, context.Canceled) {
		return err
	}
	return &silence{err}
}

func worded(address string, timeout time.Duration, err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	var unknown x509.UnknownAuthorityError
	var name x509.HostnameError
	var verify *tls.CertificateVerificationError
	switch {
	case errors.Is(err, context.Canceled):
		return err
	case errors.As(err, &unknown), errors.As(err, &name), errors.As(err, &verify):
		return fmt.Errorf("the certificate of the camera at %s is not trusted (cameras mostly sign their own): add the camera's certificate to the connection: %w", address, err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("the camera at %s did not answer within %s: check its address and that it is on: %w", address, timeout, err)
	}
	if key, _ := drv.Explain(err); key == "refused" {
		return fmt.Errorf("nothing listens at %s: check the address and the port (many cameras have ONVIF switched off, or on a port of its own, until it is switched on in their network settings): %w", address, err)
	}
	return fmt.Errorf("the camera at %s: %w", address, err)
}

// certificates are the certificates of a PEM text.
func certificates(text string) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for rest := []byte(text); ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, fmt.Errorf("the camera's certificate: %w", err)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("the camera's certificate is not a certificate in PEM form (-----BEGIN CERTIFICATE-----)")
	}
	return out, nil
}

// wait is a time to wait as people say it, in whole minutes.
func wait(d time.Duration) string {
	if m := int((d + time.Minute - 1) / time.Minute); m > 1 {
		return fmt.Sprintf("%d minutes", m)
	}
	return "a minute"
}

// off is how far a clock is off as people say it.
func off(d time.Duration) string {
	if d = d.Abs(); d >= time.Minute {
		d = d.Round(time.Minute)
	}
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(math.Round(d.Hours()/24)))
	case d >= 2*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Round(time.Hour).Hours()))
	case d >= 2*time.Minute:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	}
	return fmt.Sprintf("%d seconds", int(d.Seconds()))
}

func isSilence(err error) bool {
	var s *silence
	return errors.As(err, &s)
}

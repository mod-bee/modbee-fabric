// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: Apache-2.0

package driver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"io/fs"
	"net"
	"syscall"
)

// Problem is an error a driver words for people: a message key the gateway shows in the reader's language, with its
// values, and the error itself kept as the detail. A driver returns one where it knows what went wrong in words its
// own error does not say; Explain words the usual network failures without one.
//
// The keys the gateway words: refused, unreachable, timeout, no-such-host, certificate, tls, closed, permission,
// no-such-device, address-in-use; for a serial port, serial-parity, serial-framing, serial-break, serial-lost,
// serial-cts-low and serial-dsr-low; for a camera, camera-sign-in, camera-sign-in-needed, camera-waiting, camera-locked,
// camera-clock, camera-no-onvif, camera-https, camera-range and camera-search-cut. Values: address (host:port), host, path,
// count (characters, addresses), minutes (a wait), off (how far a clock is), most (addresses), done and all (addresses).
type Problem struct {
	Key    string
	Values map[string]string
	Err    error
}

func (p *Problem) Error() string {
	if p.Err != nil {
		return p.Err.Error()
	}
	return p.Key
}

func (p *Problem) Unwrap() error { return p.Err }

// Explain is an error's message key and values for the gateway to word, or "" when it is none of the known kinds (the
// gateway then shows the error as it is).
func Explain(err error) (string, map[string]string) {
	if err == nil {
		return "", nil
	}
	var p *Problem
	if errors.As(err, &p) && p.Key != "" {
		return p.Key, p.Values
	}
	values := map[string]string{}
	var op *net.OpError
	if errors.As(err, &op) && op.Addr != nil {
		values["address"] = op.Addr.String()
	}
	var dns *net.DNSError
	var unknownCA x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostname x509.HostnameError
	var verify *tls.CertificateVerificationError
	var alert tls.AlertError
	var record tls.RecordHeaderError
	var path *fs.PathError
	switch {
	case errors.As(err, &dns):
		return "no-such-host", map[string]string{"host": dns.Name}
	case errors.As(err, &unknownCA), errors.As(err, &invalid), errors.As(err, &hostname), errors.As(err, &verify):
		return "certificate", values
	case errors.As(err, &alert), errors.As(err, &record):
		return "tls", values
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused", values
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "unreachable", values
	case errors.Is(err, syscall.EADDRINUSE):
		return "address-in-use", values
	case errors.Is(err, context.DeadlineExceeded), isTimeout(err):
		return "timeout", values
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE),
		errors.Is(err, net.ErrClosed):
		return "closed", values
	case errors.Is(err, fs.ErrPermission):
		if errors.As(err, &path) {
			values["path"] = path.Path
		}
		return "permission", values
	case errors.Is(err, fs.ErrNotExist) && errors.As(err, &path):
		values["path"] = path.Path
		return "no-such-device", values
	}
	return "", nil
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

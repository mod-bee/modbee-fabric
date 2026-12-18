// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadr

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	oadr "github.com/otfabric/go-openadr"
	"github.com/otfabric/go-openadr/client"
	"github.com/otfabric/go-openadr/notification/mqtt"
	"github.com/otfabric/go-openadr/notification/webhook"
	"github.com/otfabric/go-openadr/notification/websocket"
)

// watched are the changes a notification brings: programs and events made, changed and removed.
var watched = []oadr.ObjectOperation{{
	Objects:    []oadr.ObjectType{oadr.ObjectProgram, oadr.ObjectEvent},
	Operations: []oadr.Operation{oadr.OperationCreate, oadr.OperationUpdate, oadr.OperationDelete},
}}

// listen sets up the notifications the connection asks for. `run` lives as long as the connection.
func (c *conn) listen(ctx, run context.Context) error {
	switch c.cfg.Notifications {
	case "mqtt":
		return c.listenMQTT(ctx)
	case "webhook":
		return c.listenWebhook(ctx)
	case "websocket":
		return c.listenWebSocket(ctx)
	}
	return nil
}

func (c *conn) listenMQTT(ctx context.Context) error {
	n, err := c.ven.Notifiers(ctx)
	if err != nil {
		return explain(err, c.cfg)
	}
	if n.MQTT == nil || len(n.MQTT.URIs) == 0 {
		return fmt.Errorf("the VTN at %s has no MQTT broker for notifications: poll, or use webhooks", c.cfg.URL)
	}
	var topics []string
	// The topics of every program and event, and those of the ones meant for this VEN (a VTN may publish an
	// event targeted at a VEN only there).
	sets := []client.TopicSet{client.AllPrograms(), client.AllEvents()}
	if c.venID != "" {
		sets = append(sets, client.ProgramsForVEN(c.venID), client.EventsForVEN(c.venID))
	}
	for _, set := range sets {
		t, err := c.ven.MQTTTopics(ctx, set)
		if err != nil {
			return explain(err, c.cfg)
		}
		c.log.Debug("OpenADR notification topics", "all", t.All, "create", t.Create, "update", t.Update, "delete", t.Delete)
		if t.All != "" {
			topics = append(topics, t.All)
			continue
		}
		for _, one := range []string{t.Create, t.Update, t.Delete} {
			if one != "" {
				topics = append(topics, one)
			}
		}
	}
	if len(topics) == 0 {
		return fmt.Errorf("the VTN at %s names no MQTT topics for this VEN", c.cfg.URL)
	}
	b := mqtt.Broker{URL: n.MQTT.URIs[0], ClientID: "modbee-ven-" + token()[:12]}
	switch n.MQTT.Authentication.Method {
	case oadr.MQTTAnonymous:
	case oadr.MQTTCertificate:
		t := &tls.Config{MinVersion: tls.VersionTLS12}
		if n.MQTT.Authentication.CACert != "" {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM([]byte(n.MQTT.Authentication.CACert)) {
				return errors.New("the VTN's broker CA holds no PEM certificate")
			}
			t.RootCAs = pool
		}
		if n.MQTT.Authentication.ClientCert != "" {
			pair, err := tls.X509KeyPair([]byte(n.MQTT.Authentication.ClientCert), []byte(n.MQTT.Authentication.ClientKey))
			if err != nil {
				return fmt.Errorf("the client certificate the VTN gave for its broker: %w", err)
			}
			t.Certificates = []tls.Certificate{pair}
		}
		b.TLS = t
	default:
		// OAUTH2_BEARER_TOKEN (or a spelling of it): the binding's user name may be "{clientID}", which stands for the
		// client's own ID; the password is the client's token, asked for again at each connection, so that an expired
		// one is never presented.
		user := strings.ReplaceAll(n.MQTT.Authentication.Username, "{clientID}", c.cfg.ClientID)
		b.Username = first(c.cfg.MqttUser, user, c.cfg.ClientID)
		switch c.cfg.MqttLogin {
		case "secret":
			b.Password = c.cfg.ClientSecret
		case "password":
			b.Password = c.cfg.MqttPassword
		default:
			b.Tokens = c.ven
		}
	}
	sub, err := mqtt.NewSubscriber(mqtt.SubscriberConfig{Broker: b, Topics: topics, Logger: c.log,
		Notify: func(context.Context, string, oadr.Notification) { c.notified() }, Metrics: fetchOnConnect{c}})
	if err != nil {
		return err
	}
	c.closers = append(c.closers, func() { _ = sub.Close() })
	return nil
}

func first(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func token() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// subscribe makes this VEN's subscription, after removing the ones an earlier connection left behind (`stale`).
func (c *conn) subscribe(ctx context.Context, ops []oadr.ObjectOperation, stale func(oadr.Subscription) bool) error {
	for s, err := range client.Each(ctx, func(ctx context.Context, pg client.Page) ([]oadr.Subscription, error) {
		return c.ven.Subscriptions(ctx, client.SubscriptionQuery{ClientName: c.cfg.VenName, Page: pg})
	}) {
		if err != nil {
			return explain(err, c.cfg)
		}
		if s.ClientName == c.cfg.VenName && len(s.ObjectOperations) > 0 && s.ObjectOperations[0].Mechanism == ops[0].Mechanism && stale(s) {
			_, _ = c.ven.DeleteSubscription(ctx, s.ID)
		}
	}
	made, err := c.ven.CreateSubscription(ctx, oadr.Subscription{ClientName: c.cfg.VenName, ObjectOperations: ops, Targets: c.cfg.targets()})
	if err != nil {
		return explain(err, c.cfg)
	}
	c.closers = append(c.closers, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = c.ven.DeleteSubscription(ctx, made.ID)
	})
	return nil
}

// hooks are the webhook listeners of the process, one per port: every connection on a port (a running one, and one
// opened to browse) has a callback path of its own there, and its own subscription.
var hooks = struct {
	sync.Mutex
	byPort map[int]*hookServer
}{byPort: map[int]*hookServer{}}

type hookServer struct {
	srv    *http.Server
	cert   string
	routes map[string]http.Handler
}

func (h *hookServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hooks.Lock()
	route := h.routes[r.URL.Path]
	hooks.Unlock()
	if route == nil {
		http.NotFound(w, r)
		return
	}
	route.ServeHTTP(w, r)
}

// hook routes a callback path to a handler on the port's listener, opened for the first path; the returned func
// removes the path, and closes the listener with the last.
func hook(port int, cert, key, path string, h http.Handler) (func(), error) {
	hooks.Lock()
	defer hooks.Unlock()
	s := hooks.byPort[port]
	if s == nil {
		l, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(port)))
		if err != nil {
			return nil, fmt.Errorf("the webhook's port %d: %w", port, err)
		}
		if cert != "" {
			pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
			if err != nil {
				_ = l.Close()
				return nil, fmt.Errorf("the webhook's certificate: %w", err)
			}
			l = tls.NewListener(l, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}})
		}
		s = &hookServer{cert: cert, routes: map[string]http.Handler{}}
		s.srv = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = s.srv.Serve(l) }()
		hooks.byPort[port] = s
	} else if s.cert != cert {
		return nil, fmt.Errorf("the webhook's port %d is another OpenADR connection's, with another certificate", port)
	}
	s.routes[path] = h
	return func() {
		hooks.Lock()
		defer hooks.Unlock()
		delete(s.routes, path)
		if len(s.routes) == 0 {
			_ = s.srv.Close()
			delete(hooks.byPort, port)
		}
	}, nil
}

// live reports whether a callback URL is one a connection of this process serves.
func live(callback string) bool {
	u, err := url.Parse(callback)
	if err != nil {
		return false
	}
	hooks.Lock()
	defer hooks.Unlock()
	for _, s := range hooks.byPort {
		if s.routes[u.Path] != nil {
			return true
		}
	}
	return false
}

// listenWebhook serves the webhook the VTN calls, at a path of this connection's own under the webhook URL, and
// subscribes it.
func (c *conn) listenWebhook(ctx context.Context) error {
	bearer := token()
	base, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(c.cfg.WebhookURL), "/"))
	if err != nil {
		return err
	}
	callback := *base
	callback.Path += "/" + token()[:16]
	h := &webhook.Handler{BearerToken: bearer, Version: oadr.Version(c.cfg.Version), Logger: c.log,
		Notify: func(context.Context, oadr.Notification) error { c.notified(); return nil }}
	unhook, err := hook(c.cfg.WebhookPort, c.cfg.WebhookCert, c.cfg.WebhookKey, callback.Path, h)
	if err != nil {
		return err
	}
	c.closers = append(c.closers, unhook)
	ops := append([]oadr.ObjectOperation(nil), watched...)
	ops[0].Mechanism, ops[0].CallbackURL, ops[0].BearerToken = oadr.MechanismWebhook, callback.String(), bearer
	return c.subscribe(ctx, ops, func(s oadr.Subscription) bool {
		cb := s.ObjectOperations[0].CallbackURL
		return strings.HasPrefix(cb, base.String()+"/") && !live(cb)
	})
}

// listenWebSocket keeps a WebSocket open to the VTN (an extension to OpenADR 3.1.0 some VTNs serve).
func (c *conn) listenWebSocket(ctx context.Context) error {
	ops := append([]oadr.ObjectOperation(nil), watched...)
	ops[0].Mechanism = oadr.MechanismWebSocket
	// A WebSocket subscription is the client's: one left by an earlier connection is never told apart from another
	// connection's of this VEN, so none is removed.
	if err := c.subscribe(ctx, ops, func(oadr.Subscription) bool { return false }); err != nil {
		return err
	}
	sub, err := websocket.NewSubscriber(websocket.SubscriberConfig{Dial: c.ven.NotificationStream, Logger: c.log,
		Notify: func(context.Context, oadr.Notification) { c.notified() }, Metrics: fetchOnConnect{c}})
	if err != nil {
		return err
	}
	c.closers = append(c.closers, func() { _ = sub.Close() })
	return nil
}

// fetchOnConnect fetches at once whenever the WebSocket opens, or the broker connection is made with its
// subscriptions: what changed before (the dial still under way, or the connection lost for a while) was told to
// nobody.
type fetchOnConnect struct{ c *conn }

func (f fetchOnConnect) OnConnected()           { f.c.notified() }
func (fetchOnConnect) OnDisconnected(err error) {}
func (fetchOnConnect) OnReceived()              {}
func (fetchOnConnect) OnPublished()             {}
func (fetchOnConnect) OnDropped()               {}

package profinetserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// Core's answers to a write: taken, refused (ok false), not taken then (ok false, retry true), or a call it refused.
func TestCoresWriteAnswersTellARefusalFromATryAgain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			TagID string `json:"tagId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch in.TagID {
		case "taken":
			_, _ = w.Write([]byte(`{"ok":true,"value":1,"quality":0}`))
		case "read-only":
			_, _ = w.Write([]byte(`{"ok":false,"error":"This tag is read-only."}`))
		case "down":
			_, _ = w.Write([]byte(`{"ok":false,"error":"The device is not connected.","retry":true}`))
		default:
			http.Error(w, `{"message":"no"}`, http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	l := coreLink{c: &northbound.Core{URL: srv.URL, Token: "t", Name: "profinet-server", HTTP: srv.Client()}}
	ctx := context.Background()
	if err := l.Write(ctx, "taken", 1, "c"); err != nil {
		t.Fatalf("taken: %v", err)
	}
	for tag, want := range map[string]bool{"read-only": true, "down": false, "token": true} {
		err := l.Write(ctx, tag, 1, "c")
		if err == nil {
			t.Fatalf("%s: no error", tag)
		}
		if refused(err) != want {
			t.Errorf("%s: refused %v, want %v (%v)", tag, refused(err), want, err)
		}
	}
	if refused(context.DeadlineExceeded) {
		t.Error("a timeout counts as refused")
	}
}

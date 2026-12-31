// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package openadrserver

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// A server that cannot start says why in a status as whole as any other: the screen that shows the error draws its
// lists too.
func TestAServerThatCannotStartSaysWhy(t *testing.T) {
	taken, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	statuses := make(chan map[string]any, 4)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/status") {
			var st map[string]any
			if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
				t.Error(err)
			}
			statuses <- st
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer core.Close()
	c := &northbound.Core{URL: core.URL, Name: "openadrserver", HTTP: core.Client()}
	if err := Run(context.Background(), c, "test", taken.Addr().(*net.TCPAddr).Port, filepath.Join(t.TempDir(), "vtn.json"), t.Logf); err == nil {
		t.Fatal("it served")
	}
	st := <-statuses
	if clients, ok := st["clients"].([]any); !ok || len(clients) != 0 {
		t.Errorf("clients: %v", st["clients"])
	}
	if last, ok := st["lastError"].(map[string]any); !ok || last["message"] == "" {
		t.Errorf("last error: %v", st["lastError"])
	} else {
		t.Log(last["message"])
	}
}

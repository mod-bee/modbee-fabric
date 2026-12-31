// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"context"
	"sort"
	"time"

	"github.com/otfabric/go-iec61850/scl"
	"github.com/otfabric/go-mms"
)

// logDataChange is the reason code of a journal entry for a value that changed (IEC 61850-8-1 8.1.3.10).
var logDataChange = mms.NewBitStringWithLength([]byte{0x40}, 7)

// seedLogs starts each log of the model from the gateway's history: the stored values of the tags bound to the
// members of its log control block's data set, for the last HistoryHours (none: 0), at most JournalEntries; the
// values that change while the server runs follow. It runs before the server answers, within a few seconds.
func (s *Server) seedLogs(ctx context.Context, c Config, r *running) {
	hours := c.HistoryHours
	if hours <= 0 {
		return
	}
	limit := orDefault(c.JournalEntries, 1000)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	from := time.Now().Add(-time.Duration(hours) * time.Hour)
	for _, ap := range r.model.ied.AccessPoints {
		if ap.Name != r.model.ap || ap.Server == nil {
			continue
		}
		for _, ld := range ap.Server.LDevices {
			domain := r.model.lds[ld.Inst]
			for _, ln := range allLNs(ld.LN0, ld.LNs) {
				for _, lcb := range ln.Logs {
					journal := "LLN0$" + lcb.LogName
					if lcb.LNClass != "" && lcb.LNClass != "LLN0" {
						journal = lcb.Prefix + lcb.LNClass + lcb.LNInst + "$" + lcb.LogName
					}
					byTag := map[string]*binding{}
					for _, ds := range ln.DataSets {
						if ds.Name != lcb.DatSet {
							continue
						}
						for _, f := range ds.FCDAs {
							ref := f.Prefix + f.LNClass + f.LNInst + "." + f.DOName
							for _, list := range r.byTag {
								for _, b := range list {
									if b.ldName == domain && b.doRef == ref && !b.sg {
										byTag[b.TagID] = b
									}
								}
							}
						}
					}
					if len(byTag) == 0 {
						continue
					}
					ids := make([]string, 0, len(byTag))
					for id := range byTag {
						ids = append(ids, id)
					}
					samples, err := s.core.History(ctx, ids, from, limit)
					if err != nil {
						s.fail("the log %s/%s did not start from the history: %v", domain, journal, err)
						continue
					}
					sort.SliceStable(samples, func(i, j int) bool { return samples[i].Time < samples[j].Time })
					for _, smp := range samples {
						b := byTag[smp.TagID]
						at, err := time.Parse(time.RFC3339Nano, smp.Time)
						if b == nil || err != nil || smp.Value == nil {
							continue
						}
						v, err := encode(b.value.bType, b.DataType, smp.Value)
						if err != nil {
							continue
						}
						ref := b.ldName + "/" + b.LN + "." + b.DO + "." + leafPath(b.value.key)
						r.srv.JournalEngine().LogEvent(domain, journal, at, []mms.JournalVariable{{Tag: ref, Value: v}, {Tag: "ReasonCode", Value: logDataChange}})
					}
				}
			}
		}
	}
}

// leafPath is the attribute path of a store key (LD/LN$FC$DO$a$b → a.b).
func leafPath(key string) string {
	n := 0
	for i := 0; i < len(key); i++ {
		if key[i] == '$' {
			n++
			if n == 3 {
				out := []byte(key[i+1:])
				for j := range out {
					if out[j] == '$' {
						out[j] = '.'
					}
				}
				return string(out)
			}
		}
	}
	return ""
}

// allLNs are a logical device's LLN0 and other logical nodes.
func allLNs(ln0 *scl.LN, lns []scl.LN) []*scl.LN {
	var out []*scl.LN
	if ln0 != nil {
		out = append(out, ln0)
	}
	for i := range lns {
		out = append(out, &lns[i])
	}
	return out
}

// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	iec "github.com/otfabric/go-iec61850"

	"github.com/mod-bee/modbee-fabric/protocols/northbound"
)

// groups is what the server keeps of the setting groups of the points bound to a setting (FC=SG): every group's
// value of each, the active and the edit group of each logical device, and the edit not yet confirmed. A client that
// activates a group, or confirms an edit of the active one, has the new values written to the tags through core's
// write path (refused when core refuses one); the values are kept in the server's folder, as an IED keeps its
// setting groups through a restart (IEC 61850-8-1 16.1).
type groups struct {
	mu      sync.Mutex
	path    string
	banks   map[string][]any          // a setting's SG key → its value in each group
	active  map[string]uint8          // logical device (domain) → its active group
	edit    map[string]uint8          // logical device → the group being edited (0: none)
	pending map[string]map[string]any // logical device → SE key → the value written, not yet confirmed
}

func (s *Server) groupsPath() string {
	if s.dir == "" {
		return ""
	}
	return filepath.Join(s.dir, "setting-groups.json")
}

func (g *groups) save() {
	if g.path == "" {
		return
	}
	b, err := json.Marshal(g.banks)
	if err == nil {
		tmp := g.path + ".tmp"
		if os.WriteFile(tmp, b, 0o644) == nil {
			_ = os.Rename(tmp, g.path)
		}
	}
}

// settingGroups is the handler of the setting group control blocks.
func (s *Server) settingGroups(r *running) iec.SettingGroupHandler {
	g := &groups{path: s.groupsPath(), banks: map[string][]any{}, active: map[string]uint8{}, edit: map[string]uint8{}, pending: map[string]map[string]any{}}
	r.groups = g
	return iec.SettingGroupHandler{
		OnActiveSGChanged: func(ctx context.Context, ld string, sg uint8) error {
			g.mu.Lock()
			writes := map[*binding]any{}
			for _, b := range r.sgBindings(ld) {
				if bank := g.banks[b.value.key]; int(sg) <= len(bank) && bank[sg-1] != nil {
					writes[b] = bank[sg-1]
				}
			}
			g.mu.Unlock()
			if err := s.writeSettings(ctx, writes); err != nil {
				return err
			}
			g.mu.Lock()
			g.active[ld] = sg
			g.mu.Unlock()
			return nil
		},
		OnEditSGSelected: func(_ context.Context, ld string, sg uint8) error {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.edit[ld] = sg
			g.pending[ld] = map[string]any{}
			return nil
		},
		OnConfirmEdit: func(ctx context.Context, ld string, sg uint8) error {
			g.mu.Lock()
			edits := map[*binding]any{}
			for seKey, v := range g.pending[ld] {
				if b := r.byKey[seKey]; b != nil {
					edits[b] = v
				}
			}
			active := g.active[ld] == sg
			g.mu.Unlock()
			if active {
				if err := s.writeSettings(ctx, edits); err != nil {
					return err
				}
			}
			g.mu.Lock()
			for b, v := range edits {
				if bank := g.banks[b.value.key]; int(sg) <= len(bank) {
					bank[sg-1] = v
				}
			}
			g.pending[ld] = map[string]any{}
			g.save()
			g.mu.Unlock()
			return nil
		},
	}
}

// sgBindings are the points bound to a setting of a setting group of the logical device ld.
func (r *running) sgBindings(ld string) []*binding {
	var out []*binding
	for _, list := range r.byTag {
		for _, b := range list {
			if b.sg && b.ldName == ld {
				out = append(out, b)
			}
		}
	}
	return out
}

// writeSettings writes settings' values to their tags through core's write path.
func (s *Server) writeSettings(ctx context.Context, writes map[*binding]any) error {
	for b, v := range writes {
		if b.ReadOnly {
			return fmt.Errorf("%w: the tag %s is read only", iec.ErrWriteAccessDenied, b.Path)
		}
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		back, err := s.core.Write(wctx, b.TagID, v, "setting group")
		cancel()
		if err == nil && !b.sg {
			s.readBack(back)
		}
		if err != nil {
			s.fail("%s: the setting group's value was refused: %v", b.Path, err)
			return fmt.Errorf("%w: %s: %v", iec.ErrWriteAccessDenied, b.Path, err)
		}
	}
	return nil
}

// restoreSettingGroups loads the kept values of the bound settings into the setting groups, and notes every group's
// value (the file's where none was kept).
func (s *Server) restoreSettingGroups(r *running) {
	e := r.srv.SettingGroupEngine()
	g := r.groups
	if e == nil || g == nil {
		return
	}
	kept := map[string][]any{}
	if raw, err := os.ReadFile(g.path); err == nil && g.path != "" {
		_ = json.Unmarshal(raw, &kept)
	}
	ctx := context.Background()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, list := range r.byTag {
		for _, b := range list {
			if !b.sg {
				continue
			}
			g.active[b.ldName] = e.GetActiveSettingGroup(b.ldName)
			var bank []any
			for sg := uint8(1); ; sg++ {
				v, err := e.SettingGroupValue(b.value.key, sg)
				if err != nil {
					break
				}
				if old := kept[b.value.key]; int(sg) <= len(old) && old[sg-1] != nil {
					if mv, err := encode(b.value.bType, b.DataType, old[sg-1]); err == nil && e.SetSettingGroupValue(ctx, b.value.key, sg, mv) == nil {
						bank = append(bank, old[sg-1])
						r.sgFilled[b.value.key] = true
						continue
					}
				}
				d, _ := decode(v, b.DataType)
				bank = append(bank, d)
			}
			g.banks[b.value.key] = bank
		}
	}
}

// fillSettingGroups gives every group of a setting the tag's value the first time the server sees it, when nothing
// was kept for it: the tag's value is where the groups start.
func (s *Server) fillSettingGroups(ctx context.Context, r *running, b *binding, v northbound.Value) {
	g := r.groups
	e := r.srv.SettingGroupEngine()
	if g == nil || e == nil || v.V == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.sgFilled[b.value.key] {
		return
	}
	mv, err := encode(b.value.bType, b.DataType, v.V)
	if err != nil {
		s.fail("%s: %v", b.Path, err)
		return
	}
	bank := g.banks[b.value.key]
	for i := range bank {
		if e.SetSettingGroupValue(ctx, b.value.key, uint8(i+1), mv) == nil {
			bank[i] = v.V
		}
	}
	r.sgFilled[b.value.key] = true
	g.save()
}

// noteEdit keeps a client's write of a setting's edit value (FC=SE) until the edit is confirmed.
func (r *running) noteEdit(b *binding, v any) {
	if r.groups == nil {
		return
	}
	r.groups.mu.Lock()
	defer r.groups.mu.Unlock()
	if r.groups.pending[b.ldName] == nil {
		r.groups.pending[b.ldName] = map[string]any{}
	}
	r.groups.pending[b.ldName][b.seKey] = v
}

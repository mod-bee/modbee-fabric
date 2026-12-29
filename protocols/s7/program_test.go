// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"context"
	"errors"
	"testing"

	"github.com/otfabric/go-s7comm/client"
	"github.com/otfabric/go-s7comm/model"
	"github.com/otfabric/go-s7comm/wire"
)

type cpu struct {
	blocks []model.BlockInfo
	no     map[model.BlockType]error
	block  error // what it says of FC1's entry
}

func (c *cpu) ListBlocks(_ context.Context, bt model.BlockType) ([]model.BlockInfo, error) {
	var out []model.BlockInfo
	for _, b := range c.blocks {
		if b.Type == bt {
			out = append(out, model.BlockInfo{Type: bt, Number: b.Number})
		}
	}
	return out, c.no[bt]
}

func (c *cpu) GetBlockInfo(_ context.Context, bt model.BlockType, n int) (*model.BlockInfo, error) {
	if c.block != nil && bt == model.BlockFC {
		return nil, c.block
	}
	for _, b := range c.blocks {
		if b.Type == bt && b.Number == n {
			return &b, nil
		}
	}
	return nil, &wire.S7Error{}
}

func TestTheProgramIsAnotherOnceItsCodeIs(t *testing.T) {
	ctx := context.Background()
	c := &cpu{no: map[model.BlockType]error{model.BlockSDB: &wire.S7Error{}}, blocks: []model.BlockInfo{
		{Type: model.BlockFC, Number: 2, CheckSum: 7}, {Type: model.BlockOB, Number: 1, CheckSum: 100, MC7Size: 40},
		{Type: model.BlockDB, Number: 1, CheckSum: 5}, {Type: model.BlockFC, Number: 1, CheckSum: 9},
	}}
	tell := func() string {
		t.Helper()
		s, err := programOf(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	was := tell()
	if len(was) != 9 {
		t.Fatalf("%q is not a short text", was)
	}
	c.blocks[0], c.blocks[3] = c.blocks[3], c.blocks[0]
	c.blocks[2].CheckSum = 6
	if now := tell(); now != was {
		t.Fatal("another order of its list, or what is in a data block, is no other program")
	}
	c.blocks[1].CheckSum = 101
	edited := tell()
	c.blocks = append(c.blocks, model.BlockInfo{Type: model.BlockFB, Number: 10})
	if added := tell(); edited == was || added == edited {
		t.Fatalf("an edited and an added block: %s, %s, %s", was, edited, added)
	}
	// A block it refuses to tell of is a part of the program; a link that went is no other program.
	c.block = &wire.S7Error{}
	if a, b := tell(), tell(); a != b {
		t.Fatal("a refused block")
	}
	c.block = client.ErrNotConnected
	if _, err := programOf(ctx, c); !errors.Is(err, client.ErrNotConnected) {
		t.Fatalf("a lost link: %v", err)
	}
	if _, err := programOf(ctx, &cpu{}); !errors.Is(err, errNoProgram) {
		t.Fatalf("a CPU that names none: %v", err)
	}
}

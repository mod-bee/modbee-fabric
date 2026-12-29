// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package s7

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/otfabric/go-s7comm/model"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
)

// programBlocks are the blocks a program is made of: its code and the hardware's configuration. Data blocks are left
// out, since a running program writes them, and so are the CPU's own (SFC, SFB).
var programBlocks = []model.BlockType{model.BlockOB, model.BlockFB, model.BlockFC, model.BlockSDB}

// directory is a CPU's list of its blocks.
type directory interface {
	ListBlocks(ctx context.Context, bt model.BlockType) ([]model.BlockInfo, error)
	GetBlockInfo(ctx context.Context, bt model.BlockType, num int) (*model.BlockInfo, error)
}

var errNoProgram = errors.New("the CPU names no blocks of a program")

// programOf tells which program a CPU runs, by the checksum and size of each of its blocks: one request a block, with
// room between them for the connection's other reads. A block whose entry the CPU refuses counts by its number alone;
// a block that could not be asked for leaves the program untold.
func programOf(ctx context.Context, d directory) (string, error) {
	var of []byte
	code := 0
	for _, bt := range programBlocks {
		list, err := d.ListBlocks(ctx, bt)
		if err != nil {
			if refused(err) && bt != model.BlockOB {
				continue // it has none of these
			}
			return "", err
		}
		byNumber(list)
		for _, b := range list {
			info, err := d.GetBlockInfo(ctx, bt, b.Number)
			switch {
			case err == nil && info != nil:
			case err == nil, refused(err):
				info = &model.BlockInfo{Number: b.Number}
			default:
				return "", err
			}
			if bt != model.BlockSDB {
				code++
			}
			of = append(of, byte(bt))
			for _, n := range []int{b.Number, int(info.CheckSum), info.MC7Size, info.LoadMemory} {
				of = binary.BigEndian.AppendUint32(of, uint32(n))
			}
		}
	}
	if code == 0 {
		return "", errNoProgram
	}
	return drv.Fingerprint(of), nil
}

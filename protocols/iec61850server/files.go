// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec61850server

import (
	"context"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/otfabric/go-mms"
)

// files are the server's file store (MMS file services): the IED's own CID file, read only.
type files map[string][]byte

type fileHandle struct {
	data []byte
	off  int
}

var served = time.Now().UTC().Truncate(time.Second)

func (f files) List(_ context.Context, req mms.FileListRequest) (*mms.FileListResult, error) {
	names := make([]string, 0, len(f))
	for name := range f {
		if strings.HasPrefix(name, req.FileSpec) && name > req.ContinueAfter {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	res := &mms.FileListResult{}
	for _, name := range names {
		if req.MaxEntries > 0 && len(res.Entries) == req.MaxEntries {
			res.MoreFollows = true
			break
		}
		res.Entries = append(res.Entries, mms.FileEntry{Name: name, Size: int64(len(f[name])), LastModified: served})
	}
	return res, nil
}

func (f files) Open(_ context.Context, path string) (mms.FileHandle, mms.FileAttributes, error) {
	data, ok := f[strings.TrimPrefix(path, "/")]
	if !ok {
		return nil, mms.FileAttributes{}, fs.ErrNotExist
	}
	return &fileHandle{data: data}, mms.FileAttributes{Size: int64(len(data)), LastModified: served}, nil
}

func (f files) Read(_ context.Context, h mms.FileHandle, maxBytes int) ([]byte, bool, error) {
	fh, ok := h.(*fileHandle)
	if !ok {
		return nil, false, fmt.Errorf("not a file of this server")
	}
	n := min(maxBytes, len(fh.data)-fh.off)
	chunk := fh.data[fh.off : fh.off+n]
	fh.off += n
	return chunk, fh.off < len(fh.data), nil
}

func (f files) Close(context.Context, mms.FileHandle) error { return nil }

// Delete, Rename and ObtainFile are refused: the store is read only.
func (f files) Delete(context.Context, string) error             { return fs.ErrPermission }
func (f files) Rename(context.Context, string, string) error     { return fs.ErrPermission }
func (f files) ObtainFile(context.Context, string, string) error { return fs.ErrPermission }

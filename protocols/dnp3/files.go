// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package dnp3

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/otfabric/go-dnp3/app"
	"github.com/otfabric/go-dnp3/client"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// ---- device attributes (group 0) ----------------------------------------------------------------------------------

// attrValue: an attribute as a Go value: text, a number, a time, the list of variations, or its octets.
func attrValue(a app.Attribute) any {
	switch a.Type {
	case app.AttrVisibleString:
		return a.Text()
	case app.AttrUnsignedInt:
		if n, err := a.Uint(); err == nil {
			return uint32(n)
		}
	case app.AttrSignedInt:
		if n, err := a.Int(); err == nil {
			return int64(n)
		}
	case app.AttrFloat:
		if f, err := a.Float(); err == nil {
			return f
		}
	case app.AttrTime:
		if len(a.Data) == 6 {
			var b [8]byte
			copy(b[:], a.Data)
			return app.Timestamp(binary.LittleEndian.Uint64(b[:])).Time().UTC()
		}
	case app.AttrList:
		if l, err := a.List(); err == nil {
			out := make([]map[string]any, len(l))
			for i, e := range l {
				out[i] = map[string]any{"variation": e.Variation, "writable": e.Writable}
			}
			return out
		}
	}
	return append([]byte(nil), a.Data...)
}

// asWire: a value as a wire type reads it, or false when it cannot be.
func asWire(v any, w pb.WireType) (any, bool) {
	if t, ok := v.(time.Time); ok {
		if w == pb.WireType_STRING || w == pb.WireType_DATETIME || w == pb.WireType_JSON {
			return t.Format(time.RFC3339Nano), true
		}
		return nil, false
	}
	switch w {
	case pb.WireType_STRING:
		if b, ok := v.([]byte); ok {
			return string(b), true
		}
		return fmt.Sprint(v), true
	case pb.WireType_BYTES:
		if b, ok := v.([]byte); ok {
			return b, true
		}
		if s, ok := v.(string); ok {
			return []byte(s), true
		}
	case pb.WireType_JSON:
		if b, ok := v.([]byte); ok {
			return string(b), true
		}
		return v, true
	case pb.WireType_UINT32, pb.WireType_INT32, pb.WireType_FLOAT64:
		f, err := number(v)
		if err != nil {
			return nil, false
		}
		switch w {
		case pb.WireType_UINT32:
			return uint64(max(f, 0)), true
		case pb.WireType_INT32:
			return int64(f), true
		}
		return f, true
	}
	return nil, false
}

func (c *conn) readAttribute(ctx context.Context, it *pb.Item, a address) (*pb.Value, error) {
	k := a.key()
	c.mu.Lock()
	r, ok := c.last[k]
	fresh := time.Since(c.attrAt[k]) < c.integrity()
	c.mu.Unlock()
	if !ok || !fresh {
		var attrs map[uint8]app.Attribute
		var err error
		if a.set > 0 {
			attrs, err = c.m.ReadAttributeSet(ctx, a.set, uint8(a.index))
		} else {
			attrs, err = c.m.ReadAttributes(ctx, uint8(a.index))
		}
		if err != nil {
			if lost(err) {
				return nil, err
			}
			return nil, nil
		}
		at, ok2 := attrs[uint8(a.index)]
		if !ok2 {
			return nil, nil
		}
		r = report{value: attrValue(at), quality: drv.QualityGood, at: time.Now().UnixMilli()}
		c.mu.Lock()
		c.last[k], c.attrAt[k] = r, time.Now()
		c.mu.Unlock()
	}
	v, ok := asWire(r.value, it.GetWireType())
	if !ok {
		return nil, nil
	}
	out := drv.ToValue(it.GetItemId(), v, r.at)
	return out, nil
}

func (c *conn) integrity() time.Duration {
	if c.cfg.IntegrityS <= 0 {
		return 300 * time.Second
	}
	return time.Duration(max(c.cfg.IntegrityS, 10)) * time.Second
}

func (c *conn) writeAttribute(ctx context.Context, it *pb.Item, a address, v any) error {
	var at app.Attribute
	switch it.GetWireType() {
	case pb.WireType_STRING:
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("%v is not text", v)
		}
		at = app.StringAttribute(s)
	case pb.WireType_UINT32:
		f, err := number(v)
		if err != nil || f < 0 || f > math.MaxUint32 || f != math.Round(f) {
			return fmt.Errorf("%v is not an unsigned 32-bit number", v)
		}
		at = app.UintAttribute(uint32(f))
	case pb.WireType_INT32:
		f, err := number(v)
		if err != nil || f < math.MinInt32 || f > math.MaxInt32 || f != math.Round(f) {
			return fmt.Errorf("%v is not a signed 32-bit number", v)
		}
		at = app.IntAttribute(int32(f))
	case pb.WireType_FLOAT64:
		f, err := number(v)
		if err != nil {
			return err
		}
		at = app.FloatAttribute(f)
	case pb.WireType_DATETIME:
		t, err := timeOf(v)
		if err != nil {
			return err
		}
		at = app.TimeAttribute(app.TimestampOf(t))
	case pb.WireType_BYTES:
		b, ok := v.([]byte)
		if !ok {
			return fmt.Errorf("%v is not bytes", v)
		}
		at = app.Attribute{Type: app.AttrOctetString, Data: b}
	default:
		return errors.New("an attribute is written as text, a number, a time or bytes")
	}
	var err error
	if a.set > 0 {
		err = c.m.WriteAttributeSet(ctx, a.set, uint8(a.index), at)
	} else {
		err = c.m.WriteAttribute(ctx, uint8(a.index), at)
	}
	if err == nil {
		c.mu.Lock()
		delete(c.attrAt, a.key())
		c.mu.Unlock()
	}
	return err
}

// ---- files (group 70) ---------------------------------------------------------------------------------------------

// maxFile: the largest file a point reads; a log or a configuration, not a firmware image.
const maxFile = 4 << 20

type capped struct{ bytes.Buffer }

func (w *capped) Write(b []byte) (int, error) {
	if w.Len()+len(b) > maxFile {
		return 0, fmt.Errorf("the file is larger than %d MiB, more than a point carries", maxFile>>20)
	}
	return w.Buffer.Write(b)
}

// fileOptions: the block size, and the key of the connection's file login when it has one.
func (c *conn) fileOptions(ctx context.Context) (client.FileOptions, error) {
	o := client.FileOptions{MaxBlockSize: uint16(min(max(c.cfg.FileBlockSize, 0), 65527))}
	if c.cfg.FileUser == "" {
		return o, nil
	}
	key, err := c.m.AuthenticateFile(ctx, c.cfg.FileUser, c.cfg.FilePassword)
	if err != nil {
		return o, err
	}
	if key == 0 {
		return o, errors.New("the outstation refused the file login")
	}
	o.AuthKey = key
	return o, nil
}

// descriptor: a file's or directory's description, as a JSON object.
func descriptor(d app.FileDescriptor) map[string]any {
	kind := "file"
	if d.Type == app.FileTypeDirectory {
		kind = "directory"
	}
	return map[string]any{"name": d.Name, "type": kind, "size": d.Size, "created": d.Created.Time().UTC().Format(time.RFC3339Nano),
		"permissions": fmt.Sprintf("%04o", uint16(d.Permissions))}
}

func (c *conn) readFile(ctx context.Context, it *pb.Item, a address) (*pb.Value, error) {
	now := time.Now().UnixMilli()
	c.files.Lock() // one file transfer at a time: an outstation serves one open file per name
	defer c.files.Unlock()
	if a.long == "delete-file" {
		c.mu.Lock()
		r, ok := c.last[a.key()]
		c.mu.Unlock()
		if !ok {
			r = report{value: false, quality: drv.QualityGood, at: now}
		}
		return value(it, r), nil
	}
	var v any
	var err error
	switch {
	case a.long == "directory":
		var o client.FileOptions
		if o, err = c.fileOptions(ctx); err == nil {
			var ds []app.FileDescriptor
			if ds, err = c.m.ListDirectory(ctx, a.path, o); err == nil {
				list := make([]map[string]any, len(ds))
				for i, d := range ds {
					list[i] = descriptor(d)
				}
				v = list
			}
		}
	case it.GetWireType() == pb.WireType_JSON:
		var d app.FileDescriptor
		if d, err = c.m.FileInfo(ctx, a.path); err == nil {
			v = descriptor(d)
		}
	default:
		var o client.FileOptions
		if o, err = c.fileOptions(ctx); err == nil {
			var buf capped
			if _, err = c.m.ReadFile(ctx, a.path, &buf, o); err == nil {
				v = buf.Bytes()
				if it.GetWireType() == pb.WireType_STRING {
					v = buf.String()
				}
			}
		}
	}
	if err != nil {
		if lost(err) {
			return nil, err
		}
		return nil, nil
	}
	return drv.ToValue(it.GetItemId(), v, now), nil
}

func (c *conn) writeFile(ctx context.Context, it *pb.Item, a address, v any, to tagOptions) error {
	c.files.Lock()
	defer c.files.Unlock()
	o, err := c.fileOptions(ctx)
	if err != nil {
		return err
	}
	switch a.long {
	case "delete-file":
		on, err := drv.Truthy(v)
		if err != nil || !on {
			return errors.New("write true to delete the file")
		}
		if err := c.m.DeleteFile(ctx, a.path, o); err != nil {
			return err
		}
		c.store(a.key(), true, drv.QualityGood, 0)
		return nil
	case "directory":
		return errors.New("a directory is read, not written")
	}
	var content []byte
	switch x := v.(type) {
	case string:
		content = []byte(x)
	case []byte:
		content = x
	default:
		return errors.New("a file is written as text or bytes")
	}
	if it.GetWireType() == pb.WireType_JSON {
		return errors.New("a file's description is read, not written: write its content as text or bytes")
	}
	o.Append = to.Append
	o.Permissions = 0o644
	_, err = c.m.WriteFile(ctx, a.path, bytes.NewReader(content), uint32(len(content)), o)
	return err
}

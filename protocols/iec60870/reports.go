// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package iec60870

import (
	"fmt"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"

	drv "github.com/mod-bee/modbee-fabric/sdk/driver"
	"github.com/mod-bee/modbee-fabric/sdk/pb"
)

// Report is a point's last value as the station sent it: one IEC 60870-5 information object, as every companion
// standard's driver keeps it.
type Report struct {
	Value   any
	Quality uint32
	At      int64
	// Type is the type identification it came in (M_ME_NC_1…): what a write commands by default, and what browse shows.
	Type asdu.TypeID
	// Coded: the value is a DPI code (1 OFF, 2 ON; 0 and 3 the station cannot tell), not a number.
	Coded bool
	// Fields is everything the information object carries, for a point read as JSON.
	Fields map[string]any
}

// quality is a report's quality flags as the gateway's: invalid or blocked is bad, not topical is stale, substituted,
// overflow or an invalid elapsed time is uncertain.
func quality(q asdu.Quality) uint32 {
	switch {
	case q&(asdu.QualityInvalid|asdu.QualityBlocked) != 0:
		return drv.QualityBad
	case q&asdu.QualityNotTopical != 0:
		return drv.QualityStale
	case q&(asdu.QualitySubstituted|asdu.QualityOverflow|asdu.QualityElapsedInvalid) != 0:
		return drv.QualityLastKnown
	}
	return drv.QualityGood
}

// flags names a quality descriptor's flags for a point read as JSON.
func flags(m map[string]any, q asdu.Quality) map[string]any {
	for f, name := range map[asdu.Quality]string{
		asdu.QualityOverflow: "overflow", asdu.QualityElapsedInvalid: "elapsedInvalid", asdu.QualityBlocked: "blocked",
		asdu.QualitySubstituted: "substituted", asdu.QualityNotTopical: "notTopical", asdu.QualityInvalid: "invalid",
	} {
		if q&f != 0 {
			m[name] = true
		}
	}
	return m
}

// stamp is when the station says the value was taken (its time tag), or `now` for a value without a valid one.
func stamp(t asdu.Timestamp, now int64) int64 {
	if t.Time.IsZero() || t.Invalid {
		return now
	}
	return t.Time.UnixMilli()
}

// decode is one monitored information object as a report; ok is false for what is not a point (a confirmation, an end
// of initialisation, file transfer).
func decode(o asdu.InformationObject, now int64) (r Report, ok bool) {
	switch v := o.(type) {
	case asdu.SinglePoint:
		r = Report{Value: v.Value, Quality: quality(v.Quality), At: stamp(v.Time, now), Fields: flags(map[string]any{"value": v.Value}, v.Quality)}
	case asdu.DoublePoint:
		r = Report{Value: int64(v.Value), Quality: quality(v.Quality), At: stamp(v.Time, now), Coded: true,
			Fields: flags(map[string]any{"value": int64(v.Value), "state": v.Value.String()}, v.Quality)}
	case asdu.StepPosition:
		r = Report{Value: int64(v.Value), Quality: quality(v.Quality), At: stamp(v.Time, now),
			Fields: flags(map[string]any{"value": int64(v.Value), "transient": v.Transient}, v.Quality)}
	case asdu.Bitstring32:
		r = Report{Value: int64(v.Value), Quality: quality(v.Quality), At: stamp(v.Time, now), Fields: flags(map[string]any{"value": int64(v.Value)}, v.Quality)}
	case asdu.MeasuredNormalized:
		r = Report{Value: v.Value.Float64(), Quality: quality(v.Quality), At: stamp(v.Time, now),
			Fields: flags(map[string]any{"value": v.Value.Float64(), "raw": int64(v.Value)}, v.Quality)}
	case asdu.MeasuredScaled:
		r = Report{Value: int64(v.Value), Quality: quality(v.Quality), At: stamp(v.Time, now), Fields: flags(map[string]any{"value": int64(v.Value)}, v.Quality)}
	case asdu.MeasuredFloat:
		r = Report{Value: float64(v.Value), Quality: quality(v.Quality), At: stamp(v.Time, now), Fields: flags(map[string]any{"value": float64(v.Value)}, v.Quality)}
	case asdu.IntegratedTotal:
		q := asdu.QualityGood
		if v.Invalid {
			q = asdu.QualityInvalid
		} else if v.Carry {
			q = asdu.QualityOverflow
		}
		r = Report{Value: int64(v.Value), Quality: quality(q), At: stamp(v.Time, now), Fields: map[string]any{"value": int64(v.Value),
			"sequence": int64(v.Sequence), "carry": v.Carry, "adjusted": v.Adjusted, "invalid": v.Invalid}}
	case asdu.ProtectionEvent:
		r = Report{Value: int64(v.State), Quality: quality(v.Quality), At: stamp(v.Time, now), Coded: true,
			Fields: flags(map[string]any{"value": int64(v.State), "state": v.State.String(), "elapsedMs": int64(v.Elapsed)}, v.Quality)}
	case asdu.ProtectionStart:
		r = Report{Value: int64(v.Events), Quality: quality(v.Quality), At: stamp(v.Time, now), Fields: flags(map[string]any{
			"value": int64(v.Events), "general": v.Events&asdu.StartGeneral != 0, "l1": v.Events&asdu.StartL1 != 0,
			"l2": v.Events&asdu.StartL2 != 0, "l3": v.Events&asdu.StartL3 != 0, "earth": v.Events&asdu.StartEarth != 0,
			"reverse": v.Events&asdu.StartReverse != 0, "durationMs": int64(v.Duration)}, v.Quality)}
	case asdu.ProtectionOutput:
		r = Report{Value: int64(v.Circuits), Quality: quality(v.Quality), At: stamp(v.Time, now), Fields: flags(map[string]any{
			"value": int64(v.Circuits), "general": v.Circuits&asdu.OutputGeneral != 0, "l1": v.Circuits&asdu.OutputL1 != 0,
			"l2": v.Circuits&asdu.OutputL2 != 0, "l3": v.Circuits&asdu.OutputL3 != 0, "operatingMs": int64(v.Operating)}, v.Quality)}
	case asdu.PackedSinglePoints:
		r = Report{Value: int64(v.Status), Quality: quality(v.Quality), At: now,
			Fields: flags(map[string]any{"value": int64(v.Status), "changed": int64(v.Changed)}, v.Quality)}
	default:
		return Report{}, false
	}
	return r, true
}

// wireOf is the wire type a point of this type identification reads as best (browse offers it).
func wireOf(t asdu.TypeID) pb.WireType {
	switch t {
	case asdu.M_SP_NA_1, asdu.M_SP_TA_1, asdu.M_SP_TB_1:
		return pb.WireType_BOOL
	case asdu.M_DP_NA_1, asdu.M_DP_TA_1, asdu.M_DP_TB_1:
		return pb.WireType_UINT8
	case asdu.M_ST_NA_1, asdu.M_ST_TA_1, asdu.M_ST_TB_1:
		return pb.WireType_INT8
	case asdu.M_BO_NA_1, asdu.M_BO_TA_1, asdu.M_BO_TB_1:
		return pb.WireType_UINT32
	case asdu.M_ME_NB_1, asdu.M_ME_TB_1, asdu.M_ME_TE_1:
		return pb.WireType_INT16
	case asdu.M_IT_NA_1, asdu.M_IT_TA_1, asdu.M_IT_TB_1:
		return pb.WireType_INT32
	case asdu.M_PS_NA_1:
		return pb.WireType_UINT16
	case asdu.M_EP_TA_1, asdu.M_EP_TB_1, asdu.M_EP_TC_1, asdu.M_EP_TD_1, asdu.M_EP_TE_1, asdu.M_EP_TF_1:
		return pb.WireType_JSON
	}
	return pb.WireType_FLOAT32
}

// coerce is a reported value as the item's wire type reads it; nil when it has no such value (a double point that is
// neither ON nor OFF, read as a bool).
func coerce(x any, w pb.WireType, coded bool) any {
	switch w {
	case pb.WireType_BOOL:
		if coded { // read as a number it stays its code
			switch n, _ := x.(int64); n {
			case 1:
				return false
			case 2:
				return true
			}
			return nil
		}
		if b, ok := x.(bool); ok {
			return b
		}
		on, _ := drv.Truthy(x)
		return on
	case pb.WireType_FLOAT32, pb.WireType_FLOAT64:
		switch n := x.(type) {
		case int64:
			return float64(n)
		case bool:
			if n {
				return 1.0
			}
			return 0.0
		}
	case pb.WireType_UINT8, pb.WireType_UINT16, pb.WireType_UINT32, pb.WireType_UINT64:
		switch n := x.(type) {
		case int64:
			return uint64(n)
		case float64:
			return uint64(n)
		case bool:
			if n {
				return uint64(1)
			}
			return uint64(0)
		}
	default:
		switch n := x.(type) {
		case float64:
			return int64(n)
		case bool:
			if n {
				return int64(1)
			}
			return int64(0)
		}
	}
	return x
}

func ValueOf(it *pb.Item, r Report) *pb.Value {
	var x any
	switch {
	case it.GetWireType() == pb.WireType_JSON && r.Fields != nil:
		x = r.Fields
	case it.GetWireType() == pb.WireType_JSON:
		x = map[string]any{"value": r.Value}
	case it.GetWireType() == pb.WireType_STRING:
		switch v := r.Value.(type) {
		case []byte:
			x = string(v)
		case string:
			x = v
		default:
			x = fmt.Sprint(v)
		}
	default:
		if x = coerce(r.Value, it.GetWireType(), r.Coded); x == nil && r.Coded {
			// Between its ends or faulty: neither ON nor OFF is claimed.
			return drv.Bad(it.GetItemId(), max(r.Quality, drv.QualityBad), r.At)
		}
	}
	v := drv.ToValue(it.GetItemId(), x, r.At)
	v.Quality = r.Quality
	return v
}

// nowMs is the time a report without a time tag is stamped with.
func NowMs() int64 { return time.Now().UnixMilli() }

// TimeOf is a written time: Unix milliseconds as a number (or its text), or an RFC 3339 text; ok false for anything
// else, and for zero.
func TimeOf(v any) (time.Time, bool) {
	var ms float64
	switch x := v.(type) {
	case int64:
		ms = float64(x)
	case uint64:
		ms = float64(x)
	case float64:
		ms = x
	case string:
		if t, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return t, true
		}
		if _, err := fmt.Sscanf(x, "%g", &ms); err != nil {
			return time.Time{}, false
		}
	default:
		return time.Time{}, false
	}
	if ms <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(ms)), true
}

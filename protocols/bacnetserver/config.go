// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

// Package bacnetserver is the gateway's northbound BACnet/IP server (otfabric's go-bacnet): one BACnet device whose
// objects are the gateway's tags by core's object map, each named by its path, its present value the tag's live value
// and its quality the object's Reliability. Clients read, find, subscribe (COV) and write a writable object's present
// value through core's one write path, audited by who sent it. Objects may report alarms through the device's
// Notification Class, keep a Trend Log and sit in Structured Views of their folders; the device may be a BBMD.
package bacnetserver

import (
	"fmt"
	"math"
	"strings"

	"github.com/otfabric/go-bacnet"
)

// Config is what core serves (GET /config).
type Config struct {
	Version   int    `json:"version"`
	Device    Device `json:"device"`
	Password  string `json:"password"`
	Interface string `json:"interface"`
	// Datalink is "ip" (BACnet/IP, the default) or "sc" (BACnet/SC through SC).
	Datalink        string       `json:"datalink"`
	SC              *SC          `json:"sc"`
	BBMD            BBMD         `json:"bbmd"`
	Notification    Notification `json:"notification"`
	StructuredViews bool         `json:"structuredViews"`
	Points          []Point      `json:"points"`
}

// Device is the device object's identity.
type Device struct {
	Instance uint32 `json:"instance"`
	// VendorID is Vendor_Identifier: the site's assigned vendor id (0, ASHRAE's, until one is set).
	VendorID    uint16 `json:"vendorId"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Location    string `json:"location"`
}

// BBMD is the server's broadcast management: the Broadcast Distribution Table's peers and foreign devices.
type BBMD struct {
	Enabled        bool     `json:"enabled"`
	Peers          []string `json:"peers"`
	ForeignDevices bool     `json:"foreignDevices"`
}

// Notification is the device's Notification Class (instance 1): priorities, acknowledgement and recipients.
type Notification struct {
	Priorities  [3]uint8    `json:"priorities"`
	AckRequired []string    `json:"ackRequired"`
	Recipients  []Recipient `json:"recipients"`
}

// Recipient is one destination of the Recipient_List.
type Recipient struct {
	Device      *uint32  `json:"device"`
	Address     *string  `json:"address"`
	Network     uint16   `json:"network"`
	ProcessID   uint32   `json:"processId"`
	Confirmed   bool     `json:"confirmed"`
	Transitions []string `json:"transitions"`
	ValidDays   uint8    `json:"validDays"`
	From        string   `json:"from"`
	To          string   `json:"to"`
}

// Events is an object's intrinsic reporting.
type Events struct {
	NotifyType  string   `json:"notifyType"`
	TimeDelay   uint32   `json:"timeDelay"`
	HighLimit   *float64 `json:"highLimit"`
	LowLimit    *float64 `json:"lowLimit"`
	Deadband    float64  `json:"deadband"`
	AlarmValues []uint32 `json:"alarmValues"`
	FaultValues []uint32 `json:"faultValues"`
}

// TrendLog is a Trend Log of the object's present value.
type TrendLog struct {
	Instance   uint32 `json:"instance"`
	Interval   uint32 `json:"interval"`
	BufferSize uint32 `json:"bufferSize"`
}

// Point is one row of the object map: a tag served as one object.
type Point struct {
	TagID        string    `json:"tagId"`
	Path         string    `json:"path"`
	DataType     string    `json:"dataType"`
	Description  string    `json:"description"`
	ObjectType   string    `json:"objectType"`
	Instance     uint32    `json:"instance"`
	Writable     bool      `json:"writable"`
	Commandable  bool      `json:"commandable"`
	Units        uint32    `json:"units"`
	COVIncrement float64   `json:"covIncrement"`
	States       uint32    `json:"states"`
	StateText    []string  `json:"stateText"`
	ActiveText   string    `json:"activeText"`
	InactiveText string    `json:"inactiveText"`
	Events       *Events   `json:"events"`
	TrendLog     *TrendLog `json:"trendLog"`
}

// family is how an object type holds its present value.
type family int

const (
	analog family = iota
	binary
	multiState
	characterString
	integer
	positiveInteger
)

// objectTypes are the object types the server serves, by their standard names.
var objectTypes = map[string]struct {
	t      bacnet.ObjectType
	family family
	input  bool
	output bool
}{
	"analog-input":           {bacnet.ObjectTypeAnalogInput, analog, true, false},
	"analog-output":          {bacnet.ObjectTypeAnalogOutput, analog, false, true},
	"analog-value":           {bacnet.ObjectTypeAnalogValue, analog, false, false},
	"binary-input":           {bacnet.ObjectTypeBinaryInput, binary, true, false},
	"binary-output":          {bacnet.ObjectTypeBinaryOutput, binary, false, true},
	"binary-value":           {bacnet.ObjectTypeBinaryValue, binary, false, false},
	"multi-state-input":      {bacnet.ObjectTypeMultiStateInput, multiState, true, false},
	"multi-state-output":     {bacnet.ObjectTypeMultiStateOutput, multiState, false, true},
	"multi-state-value":      {bacnet.ObjectTypeMultiStateValue, multiState, false, false},
	"characterstring-value":  {bacnet.ObjectTypeCharacterStringValue, characterString, false, false},
	"integer-value":          {bacnet.ObjectTypeIntegerValue, integer, false, false},
	"positive-integer-value": {bacnet.ObjectTypePositiveIntegerValue, positiveInteger, false, false},
}

// serves are the tag types each family serves (a JSON or array tag is served as its text).
var serves = map[family][]string{
	analog: {"float", "int"}, binary: {"bool", "int"}, multiState: {"int"},
	characterString: {"string", "json", "array"}, integer: {"int"}, positiveInteger: {"int"},
}

const (
	// maxInstance is the largest instance an object may have (4194303 is the wildcard).
	maxInstance = bacnet.MaxObjectInstance - 1
	// notificationClass is the instance (and number) of the device's Notification Class.
	notificationClass = 1
)

func contains[T comparable](list []T, x T) bool {
	for _, y := range list {
		if y == x {
			return true
		}
	}
	return false
}

// check is core's check of the map again: a config that does not hold is not taken (the server keeps serving the one
// it has).
func (c Config) check() error {
	if c.Device.Instance > maxInstance || c.Device.Name == "" {
		return fmt.Errorf("device %d %q: the instance is 0–%d and the name is not empty", c.Device.Instance, c.Device.Name, maxInstance)
	}
	if len(c.Password) > 20 {
		return fmt.Errorf("the password is longer than 20 characters")
	}
	if err := c.checkDatalink(); err != nil {
		return err
	}
	ids := map[string]string{}
	names := map[string]bool{c.Device.Name: true}
	logs := map[uint32]string{}
	for _, p := range c.Points {
		ot, ok := objectTypes[p.ObjectType]
		switch {
		case !ok:
			return fmt.Errorf("%s: %q is not an object type the server serves", p.Path, p.ObjectType)
		case !contains(serves[ot.family], p.DataType):
			return fmt.Errorf("%s: a %s tag is not served as %s", p.Path, p.DataType, p.ObjectType)
		case p.Instance > maxInstance:
			return fmt.Errorf("%s: the instance %d is out of 0–%d", p.Path, p.Instance, maxInstance)
		case p.Writable && (ot.input || (ot.family == characterString && p.DataType != "string")):
			return fmt.Errorf("%s: clients do not write %s of a %s tag", p.Path, p.ObjectType, p.DataType)
		case ot.family == multiState && (p.States < 1 || (len(p.StateText) > 0 && uint32(len(p.StateText)) != p.States)):
			return fmt.Errorf("%s: %d states, %d texts", p.Path, p.States, len(p.StateText))
		case p.COVIncrement < 0 || math.IsNaN(p.COVIncrement):
			return fmt.Errorf("%s: the COV increment is 0 or more", p.Path)
		case names[p.Path]:
			return fmt.Errorf("%s: the name is taken", p.Path)
		}
		key := fmt.Sprintf("%s,%d", p.ObjectType, p.Instance)
		if other, dup := ids[key]; dup {
			return fmt.Errorf("%s and %s are both %s", p.Path, other, key)
		}
		ids[key] = p.Path
		names[p.Path] = true
		if t := p.TrendLog; t != nil {
			if other, dup := logs[t.Instance]; dup || t.Instance > maxInstance || t.Interval < 1 || t.BufferSize < 1 {
				return fmt.Errorf("%s: trend log %d (interval %d s, %d records) does not hold%s", p.Path, t.Instance, t.Interval, t.BufferSize,
					map[bool]string{true: ", it is " + other + "'s", false: ""}[dup])
			}
			logs[t.Instance] = p.Path
		}
	}
	for _, r := range c.Notification.Recipients {
		if _, err := destinationOf(r); err != nil {
			return err
		}
	}
	return nil
}

// folderOf is the folder of a tag path ("" at the root).
func folderOf(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[:i]
	}
	return ""
}

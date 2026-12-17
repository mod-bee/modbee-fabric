// SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
// SPDX-License-Identifier: AGPL-3.0-only

package ieee20305

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

// The element names and plain values of IEEE 2030.5 resources, as the gateway's 2030.5 server takes and serves them
// too (its tag map names the same elements the client's addresses do).

// Element reads an element of doc as a plain value (fields.go says how); false when doc does not set it.
func Element(doc any, name string) (any, bool) { return get(doc, name) }

// SetElement writes a plain value into the element of doc, a pointer to a resource.
func SetElement(doc any, name string, x any, now time.Time) error { return set(doc, name, x, now) }

// ControlElements are the elements of a DER control (CSIP-AUS's site limits included).
func ControlElements() []string { return slices.Clone(controlElements) }

// DRLCElements are the elements of a load control (EndDeviceControl).
func DRLCElements() []string { return slices.Clone(drlcElements) }

// DERElements are the elements a device reports of its DER: status, settings, capability or availability.
func DERElements(resource string) []string { return slices.Clone(derElements[derResource(resource)]) }

// ElementsOf lists the element names of a resource type.
func ElementsOf(t reflect.Type) []string { return fieldsOf(t) }

// SetElementPath writes a plain value into a nested element of doc, its path the element names from doc down
// (dutyCycle/normalValue, DERControlBase/opModMaxLimW); an element on the way is made when doc has none.
func SetElementPath(doc any, path string, x any, now time.Time) error {
	names := strings.Split(path, "/")
	v := reflect.ValueOf(doc)
	for _, name := range names[:len(names)-1] {
		f, ok := field(v, name)
		if !ok {
			return fmt.Errorf("the resource has no element %s", name)
		}
		if f.Kind() == reflect.Pointer {
			if f.IsNil() {
				f.Set(reflect.New(f.Type().Elem()))
			}
		} else {
			f = f.Addr()
		}
		v = f
	}
	return set(v.Interface(), names[len(names)-1], x, now)
}

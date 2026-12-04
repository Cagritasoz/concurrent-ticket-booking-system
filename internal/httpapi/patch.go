package httpapi

import "encoding/json"

// patchField is one field of a JSON Merge Patch (RFC 7396) body. A field there has three states:
//
//	{}                         left out: keep the stored value
//	{"description": null}      null: clear it
//	{"description": "Gate B"}  a value: set it
//
// A pointer has only two (nil and a value), so with *string a missing description and a null one
// would both be nil. patchField records whether the field was in the body at all.
type patchField[T any] struct {
	Set   bool // the field was in the body, as a value or as null
	Null  bool // its value was null
	Value T    // the value, when Set and not Null
}

// UnmarshalJSON makes patchField a json.Unmarshaler, like a custom Jackson deserializer.
// encoding/json calls it only for fields that are in the body (with the text "null" for null),
// so a field that is left out keeps the zero patchField, whose Set is false.
func (f *patchField[T]) UnmarshalJSON(data []byte) error {
	f.Set = true
	if string(data) == "null" {
		f.Null = true
		return nil
	}
	return json.Unmarshal(data, &f.Value)
}

// setRequired applies a patch field to a required value. null sets the zero value ("" for text),
// which the service then reports as missing.
func setRequired[T any](f patchField[T], dst *T) {
	if f.Set {
		*dst = f.Value // the zero value when f.Null
	}
}

// setOptional applies a patch field to an optional value: null clears it, a value sets it.
func setOptional[T any](f patchField[T], dst **T) {
	switch {
	case f.Null:
		*dst = nil
	case f.Set:
		*dst = new(f.Value) // a new pointer, so a value shared with the stored row isn't changed
	}
}

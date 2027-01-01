// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package handlers

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
)

// decodeStrict reads one JSON object of at most limit bytes into dst.
//
// Field names have to be exact and may appear once. encoding/json matches them
// whatever their case and takes the later of two, while the audit record keeps
// the keys as they were sent: a body with "role" and "Role" was recorded as one
// role and carried out with the other.
func decodeStrict(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return err
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("body must contain exactly one JSON object")
	}
	return checkNames(json.NewDecoder(bytes.NewReader(raw)), reflect.TypeOf(dst))
}

var (
	jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// checkNames walks one value beside the type it was decoded into. A nil type
// means the names are free, and only a repetition is refused.
func checkNames(dec *json.Decoder, typ reflect.Type) error {
	for typ != nil && typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ != nil {
		if p := reflect.PointerTo(typ); p.Implements(jsonUnmarshaler) || p.Implements(textUnmarshaler) {
			typ = nil
		}
	}

	token, err := dec.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		var fields map[string]reflect.Type
		if typ != nil && typ.Kind() == reflect.Struct {
			fields = map[string]reflect.Type{}
			jsonFields(typ, fields)
		}
		seen := map[string]bool{}
		for dec.More() {
			token, err := dec.Token()
			if err != nil {
				return err
			}
			name, _ := token.(string)
			if seen[name] {
				return fmt.Errorf("%s%q", unknownFieldPrefix, name)
			}
			seen[name] = true

			var child reflect.Type
			switch {
			case fields != nil:
				var ok bool
				if child, ok = fields[name]; !ok {
					return fmt.Errorf("%s%q", unknownFieldPrefix, name)
				}
			case typ != nil && typ.Kind() == reflect.Map:
				child = typ.Elem()
			}
			if err := checkNames(dec, child); err != nil {
				return err
			}
		}
	case json.Delim('['):
		var child reflect.Type
		if typ != nil && (typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array) {
			child = typ.Elem()
		}
		for dec.More() {
			if err := checkNames(dec, child); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = dec.Token() // the closing delimiter
	return err
}

// jsonFields collects the names a struct answers to, embedded structs included.
func jsonFields(typ reflect.Type, into map[string]reflect.Type) {
	for i := range typ.NumField() {
		f := typ.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" {
			embedded := f.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct {
				jsonFields(embedded, into)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		into[name] = f.Type
	}
}

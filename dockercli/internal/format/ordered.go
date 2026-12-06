package format

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"sync"
	"text/template"
)

// Object is a JSON object decoded for a template: a map, so templates
// reach its keys as fields, whose keys keep the order the engine sent them
// in when `json` prints it, as docker's typed values print in their
// fields' order.
type Object map[string]any

// orders are the decoded objects' key orders, by map identity.
var orders sync.Map

func (o Object) order() []string {
	if o == nil {
		return nil
	}
	if v, ok := orders.Load(reflect.ValueOf(o).UnsafePointer()); ok {
		keys := v.([]string)
		if len(keys) == len(o) {
			return keys
		}
	}
	keys := make([]string, 0, len(o))
	for k := range o {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// MarshalJSON writes the object's keys in the engine's order.
func (o Object) MarshalJSON() ([]byte, error) {
	if o == nil {
		return []byte("null"), nil
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.order() {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, err := marshalNoEscape(k)
		if err != nil {
			return nil, err
		}
		buf.Write(key)
		buf.WriteByte(':')
		val, err := marshalNoEscape(o[k])
		if err != nil {
			return nil, err
		}
		buf.Write(val)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// DecodeOrdered decodes JSON for a template: objects as Object (their key
// order kept), numbers as json.Number, as docker's raw fallback decodes
// them.
func DecodeOrdered(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid character after top-level value")
	}
	return v, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			o := Object{}
			var keys []string
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, ok := kt.(string)
				if !ok {
					return nil, fmt.Errorf("invalid object key %v", kt)
				}
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				if _, dup := o[k]; !dup {
					keys = append(keys, k)
				}
				o[k] = v
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			orders.Store(reflect.ValueOf(o).UnsafePointer(), keys)
			return o, nil
		case '[':
			list := []any{}
			for dec.More() {
				v, err := decodeValue(dec)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return list, nil
		}
		return nil, fmt.Errorf("unexpected %v", t)
	default:
		return tok, nil
	}
}

// ExecuteInspect runs a docker inspect template as docker does: over the
// typed value first, and only when that fails over the engine's JSON with
// a missing key an error. The output ends with a newline.
func ExecuteInspect(w io.Writer, f string, typed any, raw []byte) error {
	t, err := Parse("", f)
	if err != nil {
		return err
	}
	if typed != nil {
		var buf bytes.Buffer
		if err := t.Execute(&buf, typed); err == nil {
			buf.WriteByte('\n')
			_, err = w.Write(buf.Bytes())
			return err
		}
	}
	return executeRaw(w, t, raw)
}

// ExecuteRaw runs a docker inspect template over an engine object, as
// docker's raw fallback runs it: a missing key is an error. The output
// ends with a newline.
func ExecuteRaw(w io.Writer, f string, raw []byte) error {
	t, err := Parse("", f)
	if err != nil {
		return err
	}
	return executeRaw(w, t, raw)
}

func executeRaw(w io.Writer, t *template.Template, raw []byte) error {
	v, err := DecodeOrdered(raw)
	if err != nil {
		return fmt.Errorf("unable to read inspect data: %w", err)
	}
	var buf bytes.Buffer
	if err := t.Option("missingkey=error").Execute(&buf, v); err != nil {
		return fmt.Errorf("template parsing error: %w", err)
	}
	buf.WriteByte('\n')
	_, err = w.Write(buf.Bytes())
	return err
}

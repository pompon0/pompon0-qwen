// Package yaml encodes and decodes Go values as YAML documents.
//
// Struct fields must be exported and have YAML tags. A field tagged "-" is
// ignored. Every other field is required unless its type is an Option.
// Integer types must have a fixed width.
package yaml

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"
)

// Marshal encodes a value as a single YAML document and returns an error
// if its type is unsupported.
func Marshal[T any](value T) ([]byte, error) {
	t := reflect.TypeFor[T]()
	c, err := make(activeTypes).build(t)
	if err != nil {
		return nil, fmt.Errorf("build(%v): %w", t, err)
	}
	node, err := c.encode(reflect.ValueOf(&value).Elem())
	if err != nil {
		return nil, err
	}
	var output bytes.Buffer
	encoder := yamlv3.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(node); err != nil {
		return nil, fmt.Errorf("Encode(): %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("Close(): %w", err)
	}
	return output.Bytes(), nil
}

// Unmarshal decodes exactly one YAML document and returns an error if the
// target type is unsupported.
func Unmarshal[T any](data []byte) (T, error) {
	var zero T
	t := reflect.TypeFor[T]()
	c, err := make(activeTypes).build(t)
	if err != nil {
		return zero, fmt.Errorf("build(%v): %w", t, err)
	}
	decoder := yamlv3.NewDecoder(bytes.NewReader(data))
	var document yamlv3.Node
	if err := decoder.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return zero, errors.New("expected a single YAML document, got none")
		}
		return zero, fmt.Errorf("Decode(): %w", err)
	}
	switch err := decoder.Decode(new(yamlv3.Node)); {
	case err == nil:
		return zero, errors.New("expected a single YAML document, got multiple")
	case !errors.Is(err, io.EOF):
		return zero, fmt.Errorf("Decode(): %w", err)
	}
	var value T
	state := decodeState{}
	if err := state.decode(c, document.Content[0], reflect.ValueOf(&value).Elem()); err != nil {
		return zero, err
	}
	return value, nil
}

type codec struct {
	encode   func(reflect.Value) (*yamlv3.Node, error)
	decode   func(*decodeState, *yamlv3.Node, reflect.Value) error
	optional bool
}

type activeTypes map[reflect.Type]bool

func (active activeTypes) build(t reflect.Type) (codec, error) {
	if active[t] {
		return codec{}, fmt.Errorf("recursive YAML type %v is unsupported", t)
	}
	active[t] = true
	defer delete(active, t)
	if isOption(t) {
		return reflect.Zero(t).Interface().(optionSchema).optionCodec(active)
	}
	switch t.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return scalarCodec(t), nil
	case reflect.Struct:
		fields, err := active.structFields(t)
		if err != nil {
			return codec{}, err
		}
		return structCodec(fields), nil
	case reflect.Slice, reflect.Array, reflect.Pointer:
		element, err := active.build(t.Elem())
		if err != nil {
			return codec{}, err
		}
		if t.Kind() == reflect.Pointer {
			return pointerCodec(t, element), nil
		}
		return sequenceCodec(t, element), nil
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return codec{}, fmt.Errorf("map key type %v must be a string", t.Key())
		}
		element, err := active.build(t.Elem())
		if err != nil {
			return codec{}, err
		}
		return mapCodec(t, element), nil
	default:
		return codec{}, fmt.Errorf("type %v has no YAML codec", t)
	}
}

type field struct {
	name  string
	index int
	codec codec
}

func (active activeTypes) structFields(t reflect.Type) ([]field, error) {
	fields := make([]field, 0, t.NumField())
	names := make(map[string]bool)
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			return nil, fmt.Errorf("field %s is not exported", f.Name)
		}
		tag, ok := f.Tag.Lookup("yaml")
		if !ok {
			return nil, fmt.Errorf("field %s is missing a yaml tag", f.Name)
		}
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		if names[name] {
			return nil, fmt.Errorf("duplicate yaml field %q", name)
		}
		if options != "" {
			return nil, fmt.Errorf("field %s has unsupported yaml options %q", f.Name, options)
		}
		c, err := active.build(f.Type)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", f.Name, err)
		}
		names[name] = true
		fields = append(fields, field{name: name, index: i, codec: c})
	}
	return fields, nil
}

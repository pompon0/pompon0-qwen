package yaml

import (
	"fmt"
	"reflect"
	"slices"

	yamlv3 "go.yaml.in/yaml/v3"
)

type decodeState struct {
	active   map[*yamlv3.Node]bool
	expanded int
}

func (s *decodeState) visit(node *yamlv3.Node, read func(*yamlv3.Node) error) error {
	if node.Kind == yamlv3.AliasNode {
		if s.active[node] {
			return fmt.Errorf("line %d: cyclic YAML alias", node.Line)
		}
		if s.active == nil {
			s.active = make(map[*yamlv3.Node]bool)
		}
		s.active[node] = true
		defer delete(s.active, node)
		return s.visit(node.Alias, read)
	}
	if len(s.active) != 0 {
		s.expanded++
		if s.expanded > 100_000 {
			return fmt.Errorf("line %d: YAML aliases expand to too many nodes", node.Line)
		}
	}
	return read(node)
}

func (s *decodeState) decode(c codec, node *yamlv3.Node, target reflect.Value) error {
	return s.visit(node, func(node *yamlv3.Node) error {
		return c.decode(s, node, target)
	})
}

func nullNode() *yamlv3.Node {
	return &yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!null", Value: "null"}
}

func stringNode(value string) *yamlv3.Node {
	return &yamlv3.Node{Kind: yamlv3.ScalarNode, Tag: "!!str", Value: value}
}

func expected(node *yamlv3.Node, kind string) error {
	return fmt.Errorf("line %d: expected %s, got %s", node.Line, kind, node.ShortTag())
}

func scalarCodec(t reflect.Type) codec {
	kind := t.Kind()
	return codec{
		encode: func(v reflect.Value) (*yamlv3.Node, error) {
			var value any
			switch kind {
			case reflect.String:
				return stringNode(v.String()), nil
			case reflect.Bool:
				value = v.Bool()
			case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				value = v.Int()
			case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				value = v.Uint()
			case reflect.Float32:
				value = float32(v.Float())
			case reflect.Float64:
				value = v.Float()
			}
			var node yamlv3.Node
			if err := node.Encode(value); err != nil {
				return nil, fmt.Errorf("Encode(%v): %w", t, err)
			}
			return &node, nil
		},
		decode: func(_ *decodeState, node *yamlv3.Node, v reflect.Value) error {
			if node.Kind != yamlv3.ScalarNode {
				return expected(node, "a scalar")
			}
			switch kind {
			case reflect.String:
				if node.ShortTag() != "!!str" {
					return expected(node, "a string")
				}
				v.SetString(node.Value)
			case reflect.Bool:
				if node.ShortTag() != "!!bool" {
					return expected(node, "a boolean")
				}
				var value bool
				if err := node.Decode(&value); err != nil {
					return fmt.Errorf("Decode(bool): %w", err)
				}
				v.SetBool(value)
			case reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				if node.ShortTag() != "!!int" {
					return expected(node, "an integer")
				}
				var value int64
				if err := node.Decode(&value); err != nil {
					return fmt.Errorf("Decode(int64): %w", err)
				}
				if v.OverflowInt(value) {
					return fmt.Errorf("line %d: integer overflows %v", node.Line, t)
				}
				v.SetInt(value)
			case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				if node.ShortTag() != "!!int" {
					return expected(node, "an unsigned integer")
				}
				var value uint64
				if err := node.Decode(&value); err != nil {
					return fmt.Errorf("Decode(uint64): %w", err)
				}
				if v.OverflowUint(value) {
					return fmt.Errorf("line %d: integer overflows %v", node.Line, t)
				}
				v.SetUint(value)
			case reflect.Float32, reflect.Float64:
				if node.ShortTag() != "!!float" && node.ShortTag() != "!!int" {
					return expected(node, "a number")
				}
				var value float64
				if err := node.Decode(&value); err != nil {
					return fmt.Errorf("Decode(float64): %w", err)
				}
				if v.OverflowFloat(value) {
					return fmt.Errorf("line %d: number overflows %v", node.Line, t)
				}
				v.SetFloat(value)
			}
			return nil
		},
	}
}

func pointerCodec(t reflect.Type, element codec) codec {
	return codec{
		encode: func(v reflect.Value) (*yamlv3.Node, error) {
			if v.IsNil() {
				return nil, fmt.Errorf("cannot encode nil %v", t)
			}
			return element.encode(v.Elem())
		},
		decode: func(s *decodeState, node *yamlv3.Node, v reflect.Value) error {
			if node.ShortTag() == "!!null" {
				return expected(node, t.Elem().String())
			}
			value := reflect.New(t.Elem())
			if err := s.decode(element, node, value.Elem()); err != nil {
				return err
			}
			v.Set(value)
			return nil
		},
	}
}

func sequenceCodec(t reflect.Type, element codec) codec {
	isSlice := t.Kind() == reflect.Slice
	return codec{
		encode: func(v reflect.Value) (*yamlv3.Node, error) {
			if isSlice && v.IsNil() {
				return nullNode(), nil
			}
			node := &yamlv3.Node{Kind: yamlv3.SequenceNode, Tag: "!!seq"}
			for i := range v.Len() {
				value, err := element.encode(v.Index(i))
				if err != nil {
					return nil, fmt.Errorf("[%d]: %w", i, err)
				}
				node.Content = append(node.Content, value)
			}
			return node, nil
		},
		decode: func(s *decodeState, node *yamlv3.Node, v reflect.Value) error {
			if isSlice && node.ShortTag() == "!!null" {
				v.SetZero()
				return nil
			}
			if node.Kind != yamlv3.SequenceNode || node.ShortTag() != "!!seq" {
				return expected(node, "a sequence")
			}
			if isSlice {
				v.Set(reflect.MakeSlice(t, len(node.Content), len(node.Content)))
			} else if len(node.Content) != v.Len() {
				return fmt.Errorf("line %d: expected %d sequence elements, got %d", node.Line, v.Len(), len(node.Content))
			}
			for i, child := range node.Content {
				if err := s.decode(element, child, v.Index(i)); err != nil {
					return fmt.Errorf("[%d]: %w", i, err)
				}
			}
			return nil
		},
	}
}

type entry struct {
	key   string
	value *yamlv3.Node
}

func (s *decodeState) mapping(node *yamlv3.Node) ([]entry, error) {
	if node.Kind != yamlv3.MappingNode || node.ShortTag() != "!!map" {
		return nil, expected(node, "a mapping")
	}
	var entries []entry
	seen := make(map[string]bool)
	var merge *yamlv3.Node
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.ShortTag() == "!!merge" {
			if merge != nil {
				return nil, fmt.Errorf("line %d: duplicate merge key", key.Line)
			}
			merge = value
			continue
		}
		var name string
		if err := s.visit(key, func(key *yamlv3.Node) error {
			if key.ShortTag() != "!!str" {
				return expected(key, "a string key")
			}
			name = key.Value
			return nil
		}); err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("line %d: duplicate field %q", key.Line, name)
		}
		seen[name] = true
		entries = append(entries, entry{key: name, value: value})
	}
	if merge == nil {
		return entries, nil
	}
	add := func(node *yamlv3.Node) error {
		items, err := s.mapping(node)
		if err != nil {
			return err
		}
		for _, item := range items {
			if !seen[item.key] {
				seen[item.key] = true
				entries = append(entries, item)
			}
		}
		return nil
	}
	err := s.visit(merge, func(node *yamlv3.Node) error {
		if node.Kind != yamlv3.SequenceNode {
			return add(node)
		}
		for _, child := range node.Content {
			if err := s.visit(child, add); err != nil {
				return err
			}
		}
		return nil
	})
	return entries, err
}

func structCodec(fields []field) codec {
	byName := make(map[string]field, len(fields))
	for _, f := range fields {
		byName[f.name] = f
	}
	return codec{
		encode: func(v reflect.Value) (*yamlv3.Node, error) {
			node := &yamlv3.Node{Kind: yamlv3.MappingNode, Tag: "!!map"}
			for _, f := range fields {
				item := v.Field(f.index)
				if f.codec.optional && item.IsZero() {
					continue
				}
				value, err := f.codec.encode(item)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", f.name, err)
				}
				node.Content = append(node.Content, stringNode(f.name), value)
			}
			return node, nil
		},
		decode: func(s *decodeState, node *yamlv3.Node, v reflect.Value) error {
			entries, err := s.mapping(node)
			if err != nil {
				return err
			}
			seen := make(map[string]bool, len(entries))
			for _, item := range entries {
				f, ok := byName[item.key]
				if !ok {
					return fmt.Errorf("line %d: unknown field %q", item.value.Line, item.key)
				}
				seen[item.key] = true
				if err := s.decode(f.codec, item.value, v.Field(f.index)); err != nil {
					return fmt.Errorf("%s: %w", f.name, err)
				}
			}
			for _, f := range fields {
				if !seen[f.name] && !f.codec.optional {
					return fmt.Errorf("line %d: required field %q is missing", node.Line, f.name)
				}
			}
			return nil
		},
	}
}

func mapCodec(t reflect.Type, element codec) codec {
	return codec{
		encode: func(v reflect.Value) (*yamlv3.Node, error) {
			if v.IsNil() {
				return nullNode(), nil
			}
			keys := make([]string, 0, v.Len())
			for key := range v.Seq() {
				keys = append(keys, key.String())
			}
			slices.Sort(keys)
			node := &yamlv3.Node{Kind: yamlv3.MappingNode, Tag: "!!map"}
			for _, key := range keys {
				value, err := element.encode(v.MapIndex(reflect.ValueOf(key).Convert(t.Key())))
				if err != nil {
					return nil, fmt.Errorf("[%q]: %w", key, err)
				}
				node.Content = append(node.Content, stringNode(key), value)
			}
			return node, nil
		},
		decode: func(s *decodeState, node *yamlv3.Node, v reflect.Value) error {
			if node.ShortTag() == "!!null" {
				v.SetZero()
				return nil
			}
			entries, err := s.mapping(node)
			if err != nil {
				return err
			}
			v.Set(reflect.MakeMapWithSize(t, len(entries)))
			for _, item := range entries {
				value := reflect.New(t.Elem()).Elem()
				if err := s.decode(element, item.value, value); err != nil {
					return fmt.Errorf("[%q]: %w", item.key, err)
				}
				v.SetMapIndex(reflect.ValueOf(item.key).Convert(t.Key()), value)
			}
			return nil
		},
	}
}

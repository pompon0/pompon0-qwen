package yaml

import (
	"reflect"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils"
	yamlv3 "go.yaml.in/yaml/v3"
)

// Option is a YAML value that may be absent. Its zero value is absent.
// Absent struct fields are omitted when encoding. Missing fields and YAML
// null decode to an absent value.
type Option[T any] struct {
	value utils.Option[T]
}

// FromOption converts an application option to a YAML option.
func FromOption[T any](value utils.Option[T]) Option[T] {
	return Option[T]{value: value}
}

// ToOption converts a YAML option to an application option.
func (o Option[T]) ToOption() utils.Option[T] {
	return o.value
}

type optionSchema interface {
	optionCodec(activeTypes) (codec, error)
}

func isOption(t reflect.Type) bool {
	return t.PkgPath() == reflect.TypeFor[Option[struct{}]]().PkgPath() &&
		strings.HasPrefix(t.Name(), "Option[")
}

func (Option[T]) optionCodec(active activeTypes) (codec, error) {
	value, err := active.build(reflect.TypeFor[T]())
	if err != nil {
		return codec{}, err
	}
	return codec{
		optional: true,
		encode: func(v reflect.Value) (*yamlv3.Node, error) {
			item, present := v.Interface().(Option[T]).value.Get()
			if !present {
				return nullNode(), nil
			}
			return value.encode(reflect.ValueOf(&item).Elem())
		},
		decode: func(state *decodeState, node *yamlv3.Node, v reflect.Value) error {
			if node.ShortTag() == "!!null" {
				v.SetZero()
				return nil
			}
			var item T
			if err := state.decode(value, node, reflect.ValueOf(&item).Elem()); err != nil {
				return err
			}
			v.Set(reflect.ValueOf(FromOption(utils.Some(item))))
			return nil
		},
	}, nil
}

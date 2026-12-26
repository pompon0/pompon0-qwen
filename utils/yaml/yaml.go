package yaml

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	yamlv2 "go.yaml.in/yaml/v2"
	"sigs.k8s.io/yaml"
)

func Marshal[T any](value T) ([]byte, error) {
	return yaml.Marshal(value)
}

func Unmarshal[T any](data []byte) (T, error) {
	var zero T

	// UnmarshalStrict reads the first document only. Check the stream before decoding the value.
	decoder := yamlv2.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(new(any)); err != nil {
		if errors.Is(err, io.EOF) {
			return zero, errors.New("expected a single YAML document, got none")
		}
		return zero, fmt.Errorf("Decode(): %w", err)
	}
	switch err := decoder.Decode(new(any)); {
	case err == nil:
		return zero, errors.New("expected a single YAML document, got multiple")
	case !errors.Is(err, io.EOF):
		return zero, fmt.Errorf("Decode(): %w", err)
	}

	var value T
	if err := yaml.UnmarshalStrict(data, &value); err != nil {
		return zero, fmt.Errorf("UnmarshalStrict(): %w", err)
	}
	return value, nil
}

package request

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils/ns"
)

// Argument encodes as a base64 string in JSON to preserve arbitrary argument bytes.
type Argument string

func (a Argument) MarshalJSON() ([]byte, error) {
	return json.Marshal([]byte(a))
}

func (a *Argument) UnmarshalJSON(data []byte) error {
	var decoded []byte
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*a = Argument(decoded)
	return nil
}

// Verify checks that the argument can be passed to a Linux process.
func (a Argument) Verify() error {
	if strings.ContainsRune(string(a), 0) {
		return fmt.Errorf("argument contains a NUL byte")
	}
	return nil
}

type Launch struct {
	User      ns.User
	Arguments []Argument
}

// Verify checks the caller IDs and forwarded arguments.
func (r Launch) Verify() error {
	if err := r.User.Verify(); err != nil {
		return fmt.Errorf("Verify(caller IDs): %w", err)
	}
	for i, arg := range r.Arguments {
		if err := arg.Verify(); err != nil {
			return fmt.Errorf("Verify(argument %d): %w", i, err)
		}
	}
	return nil
}

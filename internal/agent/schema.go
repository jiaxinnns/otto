package agent

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
)

// Schema is the small subset of JSON Schema that Otto uses. The agent CLI gets
// it as JSON, and Go checks the reply against the same definition.
type Schema struct {
	Type       string             `json:"type"`
	Enum       []string           `json:"enum,omitempty"`
	Items      *Schema            `json:"items,omitempty"`
	Properties map[string]*Schema `json:"properties,omitempty"`
	Required   []string           `json:"required,omitempty"`
	Additional *bool              `json:"additionalProperties,omitempty"`
}

// Str is a string, optionally limited to the given values.
func Str(enum ...string) *Schema { return &Schema{Type: "string", Enum: enum} }

// Bool is true or false.
func Bool() *Schema { return &Schema{Type: "boolean"} }

// Int is a whole number.
func Int() *Schema { return &Schema{Type: "integer"} }

// List is an array of items.
func List(items *Schema) *Schema { return &Schema{Type: "array", Items: items} }

// Obj is an object in which every property is required and no others are allowed.
func Obj(props map[string]*Schema) *Schema {
	s := &Schema{Type: "object", Properties: props, Additional: new(bool)}
	for k := range props {
		s.Required = append(s.Required, k)
	}
	sort.Strings(s.Required)
	return s
}

// JSON renders the schema for a CLI flag or file.
func (s *Schema) JSON() []byte {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err) // schemas are static data
	}
	return b
}

// Decode validates raw against s and unmarshals it into out.
func (s *Schema) Decode(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		return fmt.Errorf("agent returned no structured answer")
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return fmt.Errorf("agent answer is not JSON: %w", err)
	}
	if err := s.check("answer", v); err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// accepts reports whether raw is a valid answer.
func (s *Schema) accepts(raw json.RawMessage) bool {
	var v any
	return s.Decode(raw, &v) == nil
}

func (s *Schema) check(path string, v any) error {
	wrong := func() error { return fmt.Errorf("%s: expected %s, got %T", path, s.Type, v) }
	switch s.Type {
	case "string":
		str, ok := v.(string)
		if !ok {
			return wrong()
		}
		if len(s.Enum) > 0 && !slices.Contains(s.Enum, str) {
			return fmt.Errorf("%s: %q is not one of %v", path, str, s.Enum)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return wrong()
		}
	case "integer":
		if n, ok := v.(float64); !ok || n != float64(int64(n)) {
			return wrong()
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return wrong()
		}
		for i, item := range list {
			if err := s.Items.check(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
				return err
			}
		}
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return wrong()
		}
		for _, k := range s.Required {
			if _, ok := m[k]; !ok {
				return fmt.Errorf("%s: missing %q", path, k)
			}
		}
		for k, item := range m {
			prop, ok := s.Properties[k]
			if !ok {
				return fmt.Errorf("%s: unexpected %q", path, k)
			}
			if err := prop.check(path+"."+k, item); err != nil {
				return err
			}
		}
	}
	return nil
}

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// Reject unsupported constraints before submission. Validation never invokes a
// remote resolver or starts another turn, even when the result is malformed.
func loadRunSchema(arg string) (func(string) error, string, error) {
	if arg == "" {
		return nil, "", nil
	}
	source, text := "inline", strings.TrimSpace(arg)
	if text == "json" {
		source, text = "json", "{}"
	} else if !strings.HasPrefix(text, "{") {
		path, err := filepath.Abs(arg)
		if err != nil {
			return nil, "", fmt.Errorf("INVALID_SCHEMA: %w", err)
		}
		source = path
		text, err = readRunTextFile(path)
		if err != nil {
			return nil, "", fmt.Errorf("INVALID_SCHEMA: %w", err)
		}
	}
	schema, err := decodeRunJSON(text)
	if err != nil {
		return nil, "", fmt.Errorf("INVALID_SCHEMA: %w", err)
	}
	if err := checkRunSchema(schema, "$"); err != nil {
		return nil, "", fmt.Errorf("INVALID_SCHEMA: %w", err)
	}
	return func(text string) error {
		value, err := decodeRunJSON(text)
		if err != nil {
			return fmt.Errorf("expected a single JSON result: %w", err)
		}
		return validateRunValue(schema.(map[string]any), value, "$")
	}, source, nil
}

func decodeRunJSON(text string) (any, error) {
	if !utf8.ValidString(text) || !json.Valid([]byte(text)) {
		return nil, fmt.Errorf("expected one UTF-8 JSON document")
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	err := dec.Decode(&v)
	return v, err
}

func checkRunSchema(raw any, path string) error {
	s, ok := raw.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: expected a schema object", path)
	}
	for key, value := range s {
		valid := true
		switch key {
		case "type":
			switch value {
			case "object", "array", "string", "boolean", "number", "integer", "null":
			default:
				valid = false
			}
		case "properties":
			props, ok := value.(map[string]any)
			valid = ok
			for name, sub := range props {
				if err := checkRunSchema(sub, path+"."+name); err != nil {
					return err
				}
			}
		case "required":
			names, ok := value.([]any)
			valid = ok
			seen := map[string]bool{}
			for _, v := range names {
				name, ok := v.(string)
				if !ok || seen[name] {
					valid = false
					break
				}
				seen[name] = true
			}
		case "additionalProperties":
			_, valid = value.(bool)
		case "items":
			if err := checkRunSchema(value, path+"[]"); err != nil {
				return err
			}
		case "enum":
			values, ok := value.([]any)
			valid = ok && len(values) > 0
		case "const":
		case "title", "description", "$schema":
			_, valid = value.(string)
		default:
			return fmt.Errorf("%s: unsupported schema keyword %q", path, key)
		}
		if !valid {
			return fmt.Errorf("%s: invalid %s", path, key)
		}
	}
	return nil
}

// Normalize validated JSON decimals without expanding large powers of ten.
func decimalParts(n json.Number) (string, *big.Int) {
	text, exp, _ := strings.Cut(strings.ToLower(n.String()), "e")
	scale := new(big.Int)
	if exp != "" {
		scale.SetString(exp, 10)
	}
	whole, fraction, _ := strings.Cut(strings.TrimPrefix(text, "-"), ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "0", new(big.Int)
	}
	coeff := strings.TrimRight(digits, "0")
	scale.Add(scale, big.NewInt(int64(len(digits)-len(coeff)-len(fraction))))
	if text[0] == '-' {
		coeff = "-" + coeff
	}
	return coeff, scale
}

func equalRunJSON(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		c, e := decimalParts(x)
		d, f := decimalParts(y)
		return c == d && e.Cmp(f) == 0
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, equalRunJSON)
	case map[string]any:
		y, ok := b.(map[string]any)
		return ok && maps.EqualFunc(x, y, equalRunJSON)
	default:
		return a == b
	}
}

func validateRunValue(s map[string]any, v any, path string) error {
	if choices, ok := s["enum"].([]any); ok && !slices.ContainsFunc(choices, func(x any) bool { return equalRunJSON(x, v) }) {
		return fmt.Errorf("%s: value not in enum", path)
	}
	if want, ok := s["const"]; ok && !equalRunJSON(want, v) {
		return fmt.Errorf("%s: value differs from const", path)
	}
	want, _ := s["type"].(string)
	kind := "null"
	switch x := v.(type) {
	case string:
		kind = "string"
	case bool:
		kind = "boolean"
	case json.Number:
		kind = "number"
		if want == "integer" {
			if _, scale := decimalParts(x); scale.Sign() >= 0 {
				kind = "integer"
			}
		}
	case []any:
		kind = "array"
		if item, ok := s["items"].(map[string]any); ok {
			for i, elem := range x {
				if err := validateRunValue(item, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	case map[string]any:
		kind = "object"
		required, _ := s["required"].([]any)
		for _, key := range required {
			if _, ok := x[key.(string)]; !ok {
				return fmt.Errorf("%s: missing required property %q", path, key)
			}
		}
		props, _ := s["properties"].(map[string]any)
		for name, value := range x {
			if child, ok := props[name]; ok {
				if err := validateRunValue(child.(map[string]any), value, path+"."+name); err != nil {
					return err
				}
			} else if s["additionalProperties"] == false {
				return fmt.Errorf("%s: unexpected property %q", path, name)
			}
		}
	}
	if want != "" && kind != want {
		return fmt.Errorf("%s: expected %s, got %s", path, want, kind)
	}
	return nil
}

package schema

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestValidate_Accepts(t *testing.T) {
	cases := []struct{ name, schema, value string }{
		{"empty schema", ``, `{"anything":[1,2]}`},
		{"object", `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}`, `{"n":3}`},
		{"integer as float literal", `{"type":"integer"}`, `4.0`},
		{"nullable", `{"type":["string","null"]}`, `null`},
		{"enum", `{"enum":["a","b"]}`, `"b"`},
		{"array items", `{"type":"array","items":{"type":"string"},"maxItems":2}`, `["x","y"]`},
		{"string length counts runes", `{"type":"string","maxLength":2}`, `"你好"`},
		{"range", `{"type":"number","minimum":0,"maximum":10}`, `10`},
		{"unknown keyword ignored", `{"type":"string","x-custom":1}`, `"ok"`},
		{"additional allowed by default", `{"type":"object","properties":{"a":{"type":"string"}}}`, `{"a":"1","b":2}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := Validate(json.RawMessage(c.schema), json.RawMessage(c.value)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidate_Rejects(t *testing.T) {
	cases := []struct{ name, schema, value, wantPath string }{
		{"wrong type", `{"type":"object","properties":{"n":{"type":"integer"}}}`, `{"n":"3"}`, "$.n"},
		{"float for integer", `{"type":"integer"}`, `3.5`, "$"},
		{"missing required", `{"type":"object","required":["id"]}`, `{}`, "$"},
		{"additional forbidden", `{"type":"object","properties":{"a":{}},"additionalProperties":false}`, `{"a":1,"b":2}`, "$.b"},
		{"additional schema", `{"type":"object","additionalProperties":{"type":"number"}}`, `{"x":"no"}`, "$.x"},
		{"enum miss", `{"enum":["a","b"]}`, `"c"`, "$"},
		{"nested array item", `{"type":"array","items":{"type":"object","properties":{"q":{"type":"integer"}}}}`, `[{"q":1},{"q":"two"}]`, "$[1].q"},
		{"too many items", `{"type":"array","maxItems":1}`, `[1,2]`, "$"},
		{"string too short", `{"type":"string","minLength":3}`, `"ab"`, "$"},
		{"below minimum", `{"type":"number","minimum":1}`, `0`, "$"},
		{"schema false", `false`, `1`, "$"},
		{"not json", `{"type":"string"}`, `{oops`, ""},
		{"trailing data", `{"type":"string"}`, `"a" "b"`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Validate(json.RawMessage(c.schema), json.RawMessage(c.value))
			if err == nil {
				t.Fatal("expected error")
			}
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("error should wrap ErrInvalid: %v", err)
			}
			if c.wantPath != "" && !strings.Contains(err.Error(), c.wantPath+":") {
				t.Fatalf("error %q should mention path %s", err, c.wantPath)
			}
		})
	}
}

func TestValidate_BadSchema(t *testing.T) {
	err := Validate(json.RawMessage(`{bad`), json.RawMessage(`1`))
	if err == nil || errors.Is(err, ErrInvalid) {
		t.Fatalf("bad schema should be a schema error, not a validation error: %v", err)
	}
}

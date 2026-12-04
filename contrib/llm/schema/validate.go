// Package schema 提供一个标准库实现的 JSON Schema 子集校验器,用于校验工具参数与结构化输出。
//
// 支持的关键字:type、enum、properties、required、additionalProperties、items、
// minItems、maxItems、minLength、maxLength、minimum、maximum。未知关键字忽略(宽松)。
// 不支持 $ref、组合关键字(allOf/anyOf/oneOf)与正则 pattern;需要时请用完整校验库。
package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"
)

// ErrInvalid 表示值不符合 schema。具体原因见 error 文本中的路径。
var ErrInvalid = errors.New("schema: value does not match schema")

// Validate 用 schema 校验 value(两者都是 JSON 文本)。schema 为空时视为任意值。
// 返回的 error 包装了 ErrInvalid,文本里带出错路径,例如 "$.items[2].qty: expected integer".
func Validate(schemaJSON, value json.RawMessage) error {
	if len(bytes.TrimSpace(schemaJSON)) == 0 {
		return nil
	}
	var s any
	if err := json.Unmarshal(schemaJSON, &s); err != nil {
		return fmt.Errorf("schema: invalid schema json: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(value))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("%w: value is not valid json: %v", ErrInvalid, err)
	}
	if dec.More() {
		return fmt.Errorf("%w: trailing data after json value", ErrInvalid)
	}
	return check(s, v, "$")
}

func check(s, v any, path string) error {
	sm, ok := s.(map[string]any)
	if !ok {
		// true/false 或其他非对象:true 接受任意值,false 拒绝。
		if b, isBool := s.(bool); isBool && !b {
			return fail(path, "schema is false")
		}
		return nil
	}

	if t, ok := sm["type"]; ok {
		if err := checkType(t, v, path); err != nil {
			return err
		}
	}
	if enum, ok := sm["enum"].([]any); ok {
		if !inEnum(enum, v) {
			return fail(path, "value not in enum")
		}
	}

	switch val := v.(type) {
	case map[string]any:
		if err := checkObject(sm, val, path); err != nil {
			return err
		}
	case []any:
		if err := checkArray(sm, val, path); err != nil {
			return err
		}
	case string:
		n := utf8.RuneCountInString(val)
		if min, ok := num(sm["minLength"]); ok && float64(n) < min {
			return fail(path, fmt.Sprintf("string shorter than %v", min))
		}
		if max, ok := num(sm["maxLength"]); ok && float64(n) > max {
			return fail(path, fmt.Sprintf("string longer than %v", max))
		}
	case json.Number:
		f, _ := val.Float64()
		if min, ok := num(sm["minimum"]); ok && f < min {
			return fail(path, fmt.Sprintf("less than minimum %v", min))
		}
		if max, ok := num(sm["maximum"]); ok && f > max {
			return fail(path, fmt.Sprintf("greater than maximum %v", max))
		}
	}
	return nil
}

func checkObject(sm, obj map[string]any, path string) error {
	props, _ := sm["properties"].(map[string]any)
	if req, ok := sm["required"].([]any); ok {
		for _, r := range req {
			name, _ := r.(string)
			if _, present := obj[name]; !present {
				return fail(path, fmt.Sprintf("missing required property %q", name))
			}
		}
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys) // 保证错误信息稳定
	for _, k := range keys {
		child := path + "." + k
		if ps, ok := props[k]; ok {
			if err := check(ps, obj[k], child); err != nil {
				return err
			}
			continue
		}
		switch ap := sm["additionalProperties"].(type) {
		case bool:
			if !ap {
				return fail(child, "additional property not allowed")
			}
		case map[string]any:
			if err := check(ap, obj[k], child); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkArray(sm map[string]any, arr []any, path string) error {
	if min, ok := num(sm["minItems"]); ok && float64(len(arr)) < min {
		return fail(path, fmt.Sprintf("fewer than %v items", min))
	}
	if max, ok := num(sm["maxItems"]); ok && float64(len(arr)) > max {
		return fail(path, fmt.Sprintf("more than %v items", max))
	}
	if items, ok := sm["items"]; ok {
		for i, el := range arr {
			if err := check(items, el, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkType(t any, v any, path string) error {
	var names []string
	switch tv := t.(type) {
	case string:
		names = []string{tv}
	case []any:
		for _, x := range tv {
			if s, ok := x.(string); ok {
				names = append(names, s)
			}
		}
	default:
		return nil
	}
	for _, n := range names {
		if typeMatches(n, v) {
			return nil
		}
	}
	return fail(path, fmt.Sprintf("expected %s, got %s", strings.Join(names, " or "), jsonType(v)))
}

func typeMatches(name string, v any) bool {
	switch name {
	case "null":
		return v == nil
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		if _, err := n.Int64(); err == nil {
			return true
		}
		f, err := n.Float64()
		return err == nil && f == math.Trunc(f) && !math.IsInf(f, 0)
	}
	return false
}

func jsonType(v any) string {
	switch v := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case json.Number:
		if typeMatches("integer", v) {
			return "integer"
		}
		return "number"
	}
	return "unknown"
}

func inEnum(enum []any, v any) bool {
	want, err := canonical(v)
	if err != nil {
		return false
	}
	for _, e := range enum {
		got, err := canonical(e)
		if err == nil && bytes.Equal(got, want) {
			return true
		}
	}
	return false
}

// canonical 把值序列化为确定性的 JSON,用于 enum 比较(对象键已排序)。
func canonical(v any) ([]byte, error) {
	return json.Marshal(v)
}

func num(x any) (float64, bool) {
	switch n := x.(type) {
	case float64:
		return n, true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func fail(path, msg string) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalid, path, msg)
}

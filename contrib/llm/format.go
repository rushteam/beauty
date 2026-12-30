package llm

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/rushteam/beauty/contrib/llm/schema"
)

// ---- 结构化输出 Format 抽象 ----
//
// Format/Unmarshal 函数对:统一不同 provider 的结构化输出(json_schema)支持。
// Format 从 Go 类型生成 ResponseFormat;Unmarshal 从 Response 反序列化到目标类型。
// Provider 可提供自己的实现以处理特殊 wire format;默认实现基于 json.Marshal/Unmarshal。

// FormatFunc 从 Go 类型的 reflect.Type 生成 ResponseFormat(含 JSON Schema)。
type FormatFunc func(t reflect.Type) (*ResponseFormat, error)

// UnmarshalFunc 从模型响应反序列化到 Go 值。
type UnmarshalFunc func(resp *Response, target any) error

// TypedOutput 封装类型安全的结构化输出配置。
// 使用泛型构造,携带 Format 和 Unmarshal 函数。
type TypedOutput[T any] struct {
	format    *ResponseFormat
	unmarshal UnmarshalFunc
}

// NewTypedOutput 为类型 T 创建结构化输出配置。
// 自动生成 JSON Schema 并注册反序列化函数。
func NewTypedOutput[T any](name string, opts ...SchemaOption) (*TypedOutput[T], error) {
	cfg := &schemaConfig{strict: true}
	for _, o := range opts {
		o(cfg)
	}
	var zero T
	schema, err := generateSchema(reflect.TypeOf(zero))
	if err != nil {
		return nil, fmt.Errorf("llm: generate schema for %T: %w", zero, err)
	}
	rf := &ResponseFormat{
		Type: "json_schema",
		JSONSchema: &JSONSchema{
			Name:   name,
			Schema: schema,
			Strict: cfg.strict,
		},
	}
	return &TypedOutput[T]{
		format: rf,
		unmarshal: func(resp *Response, target any) error {
			return json.Unmarshal([]byte(resp.Content), target)
		},
	}, nil
}

// Format 返回给请求使用的 ResponseFormat。
func (t *TypedOutput[T]) Format() *ResponseFormat { return t.format }

// Unmarshal 从 Response 反序列化为 T。
func (t *TypedOutput[T]) Unmarshal(resp *Response) (T, error) {
	var result T
	if err := t.unmarshal(resp, &result); err != nil {
		return result, fmt.Errorf("llm: unmarshal typed output: %w", err)
	}
	return result, nil
}

// ApplyTo 把结构化输出配置应用到请求上。
func (t *TypedOutput[T]) ApplyTo(req *Request) {
	req.ResponseFormat = t.format
}

// SchemaOption 配置 schema 生成。
type SchemaOption func(*schemaConfig)

type schemaConfig struct {
	strict bool
}

// WithStrict 控制是否启用 strict 模式(默认 true)。
func WithStrict(strict bool) SchemaOption {
	return func(c *schemaConfig) { c.strict = strict }
}

// GenerateSchema 从 Go 类型生成 JSON Schema(简化版,覆盖常用类型)。
// 供 Tool 参数、结构化输出等场景复用。字段支持 description、example、
// 逗号分隔的标量 enum、数值 minimum/maximum。声明错误返回字段路径。
func GenerateSchema(t reflect.Type) (json.RawMessage, error) {
	return generateSchema(t)
}

// generateSchema 从 Go 类型生成 JSON Schema(简化版,覆盖常用类型)。
func generateSchema(t reflect.Type) (json.RawMessage, error) {
	schema, err := buildSchema(t, make(map[reflect.Type]bool))
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	return b, nil
}

func buildSchema(t reflect.Type, stack map[reflect.Type]bool) (map[string]any, error) {
	if t == nil {
		return nil, fmt.Errorf("llm: missing schema type")
	}
	if stack[t] {
		return nil, fmt.Errorf("llm: recursive schema type %v", t)
	}
	stack[t] = true
	defer delete(stack, t)
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	switch t.Kind() {
	case reflect.Bool:
		return map[string]any{"type": "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}, nil
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}, nil
	case reflect.String:
		return map[string]any{"type": "string"}, nil
	case reflect.Slice, reflect.Array, reflect.Map:
		elem, err := buildSchema(t.Elem(), stack)
		if err != nil {
			return nil, err
		}
		if t.Kind() == reflect.Map {
			return map[string]any{"type": "object", "additionalProperties": elem}, nil
		}
		return map[string]any{"type": "array", "items": elem}, nil
	case reflect.Struct:
		properties := map[string]any{}
		var required []string
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name := f.Tag.Get("json")
			if name == "-" {
				continue
			}
			omitempty := false
			if idx := len(name) - 1; idx >= 0 {
				parts := splitJSONTag(name)
				name = parts[0]
				for _, p := range parts[1:] {
					if p == "omitempty" {
						omitempty = true
					}
				}
			}
			if name == "" {
				name = f.Name
			}
			child, err := buildSchema(f.Type, stack)
			if err == nil {
				err = applyFieldTags(f, child)
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			properties[name] = child
			if !omitempty {
				required = append(required, name)
			}
		}
		schema := map[string]any{
			"type":                 "object",
			"properties":           properties,
			"additionalProperties": false,
		}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema, nil
	default:
		return map[string]any{"type": "string"}, nil
	}
}

func splitJSONTag(tag string) []string {
	var parts []string
	start := 0
	for i := range len(tag) {
		if tag[i] == ',' {
			parts = append(parts, tag[start:i])
			start = i + 1
		}
	}
	parts = append(parts, tag[start:])
	return parts
}

func applyFieldTags(f reflect.StructField, dst map[string]any) error {
	if desc := f.Tag.Get("description"); desc != "" {
		dst["description"] = desc
	}
	for _, key := range []string{"minimum", "maximum"} {
		raw, ok := f.Tag.Lookup(key)
		if !ok {
			continue
		}
		n, err := strconv.ParseFloat(raw, 64)
		if (dst["type"] != "integer" && dst["type"] != "number") || err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
			return fmt.Errorf("invalid %s %q for %s", key, raw, dst["type"])
		}
		dst[key] = n
	}
	if lo, ok := dst["minimum"].(float64); ok {
		if hi, ok := dst["maximum"].(float64); ok && lo > hi {
			return fmt.Errorf("minimum exceeds maximum")
		}
	}
	if raw, ok := f.Tag.Lookup("enum"); ok {
		if dst["type"] == "object" || dst["type"] == "array" {
			return fmt.Errorf("enum requires a scalar")
		}
		var values []any
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return fmt.Errorf("empty enum member")
			}
			value, err := fieldValue(dst, part)
			if err != nil {
				return fmt.Errorf("enum %q: %w", part, err)
			}
			values = append(values, value)
		}
		dst["enum"] = values
	}
	if raw, ok := f.Tag.Lookup("example"); ok {
		value, err := fieldValue(dst, raw)
		if err != nil {
			return fmt.Errorf("example: %w", err)
		}
		dst["examples"] = []any{value}
	}
	return nil
}

func fieldValue(dst map[string]any, raw string) (any, error) {
	var value any = raw
	if dst["type"] != "string" {
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			return nil, err
		}
	}
	def, err := json.Marshal(dst)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return value, schema.Validate(def, data)
}

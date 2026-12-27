package card

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"
)

// object 保留原始值供严格校验。拒绝重复字段，防止不同解析器取到不同的 card_type。
func object(data []byte, path string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("%s: expected object", path)
	}
	out := make(map[string]json.RawMessage)
	for dec.More() {
		k, err := dec.Token()
		key, ok := k.(string)
		if err != nil || !ok {
			return nil, fmt.Errorf("%s: invalid key", path)
		}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("%s.%s: duplicate field", path, key)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("%s.%s: %w", path, key, err)
		}
		out[key] = raw
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, fmt.Errorf("%s: invalid object", path)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: trailing data", path)
	}
	return out, nil
}

// encoding/json 默认会忽略未知字段并匹配大小写。按具体模型的 json 标签逐层检查。
func checkFields(fields map[string]json.RawMessage, t reflect.Type, path string) error {
	types := make(map[string]reflect.Type)
	for _, f := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			types[name] = f.Type
		}
	}
	for name, raw := range fields {
		field := types[name]
		p := path + "." + name
		if field == nil {
			return fmt.Errorf("%s: unknown field", p)
		}
		if err := checkValue(raw, field, p); err != nil {
			return err
		}
	}
	return nil
}
func checkValue(raw []byte, t reflect.Type, path string) error {
	if bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("%s: unexpected null", path)
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		fields, err := object(raw, path)
		if err != nil {
			return err
		}
		return checkFields(fields, t, path)
	case reflect.Slice:
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return fmt.Errorf("%s: expected list", path)
		}
		for i, v := range items {
			if err := checkValue(v, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	default:
		if err := json.Unmarshal(raw, reflect.New(t).Interface()); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return nil
}

func Parse(data []byte) (TemplateCard, error) {
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("template_card: invalid UTF-8")
	}
	fields, err := object(data, "template_card")
	if err != nil {
		return nil, err
	}
	delete(fields, "task_id")
	var kind Type
	if json.Unmarshal(fields["card_type"], &kind) != nil {
		return nil, invalid("card_type")
	}
	delete(fields, "card_type")
	var c TemplateCard
	switch kind {
	case TextNotice:
		c = &TextNoticeCard{}
	case NewsNotice:
		c = &NewsNoticeCard{}
	case ButtonInteraction:
		c = &ButtonInteractionCard{}
	case VoteInteraction:
		c = &VoteInteractionCard{}
	case MultipleInteraction:
		c = &MultipleInteractionCard{}
	default:
		return nil, invalid("card_type")
	}
	if err := checkFields(fields, reflect.TypeOf(c).Elem(), "template_card"); err != nil {
		return nil, err
	}
	data, err = json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, c); err != nil {
		return nil, err
	}
	if err = c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Prepared 是一次调用的不可变公共载荷，目标之间只替换 task_id。
type Prepared struct {
	fields      map[string]json.RawMessage
	Interactive bool
}

func Prepare(c TemplateCard) (Prepared, error) {
	// 禁止通过嵌入接口的外部包装类型绕过校验或覆盖序列化结果。
	switch c.(type) {
	case *TextNoticeCard, *NewsNoticeCard, *ButtonInteractionCard, *VoteInteractionCard, *MultipleInteractionCard:
	default:
		return Prepared{}, invalid("card_type")
	}
	if reflect.ValueOf(c).IsNil() {
		return Prepared{}, invalid("card_type")
	}
	if err := c.validate(); err != nil {
		return Prepared{}, err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return Prepared{}, err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(raw, &fields); err != nil {
		return Prepared{}, err
	}
	fields["card_type"], _ = json.Marshal(c.kind())
	return Prepared{fields: fields, Interactive: c.interactive()}, nil
}
func (p Prepared) Render(id string) map[string]json.RawMessage {
	fields := make(map[string]json.RawMessage, len(p.fields)+1)
	for key, v := range p.fields {
		fields[key] = v
	}
	if id != "" {
		fields["task_id"], _ = json.Marshal(id)
	}
	return fields
}

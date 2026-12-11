package activity

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"nongyu-backend-plus/internal/apperr"
)

// FieldType 是动态临时表允许的列类型闭集。
//
// 为什么必须用闭集而不是透传 SQL 类型字符串：动态建表会直接拼进 DDL，
// 闭集查表把所有类型名锁定为固定常量，彻底杜绝通过类型字段注入 DDL。
type FieldType string

const (
	FieldText      FieldType = "text"
	FieldInt       FieldType = "int"
	FieldFloat     FieldType = "float"
	FieldBool      FieldType = "bool"
	FieldJSON      FieldType = "json"
	FieldTimestamp FieldType = "timestamp"
)

const (
	// MaxTempSchemaFields 限制单个活动临时表的最大自定义列数，避免宽表拖垮库。
	MaxTempSchemaFields = 32
	// MaxFieldLabelRunes 限制前端展示标签长度。
	MaxFieldLabelRunes = 64
	// MaxTextFieldRunes 限制单个 text 字段最大字符数。
	MaxTextFieldRunes = 4000
	// MaxJSONFieldBytes 限制单个 json 字段序列化后的最大字节数。
	MaxJSONFieldBytes = 16 * 1024
)

// FieldSpec 描述动态临时表中的一个自定义列。
type FieldSpec struct {
	Name     string    `json:"name"`
	Type     FieldType `json:"type"`
	Required bool      `json:"required,omitempty"`
	Label    string    `json:"label,omitempty"`
}

var (
	tempTableNameRe = regexp.MustCompile(`^act_tmp_[1-9][0-9]*$`)
	fieldNameRe     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

// reservedColumns 是每张动态临时表固定自带的系统列，自定义字段不得与之冲突。
var reservedColumns = map[string]struct{}{
	"id":         {},
	"user_id":    {},
	"created_at": {},
	"updated_at": {},
}

// TempTableName 按固定模板生成活动对应的动态物理表名；id <= 0 返回空串。
func TempTableName(id int64) string {
	if id <= 0 {
		return ""
	}
	return fmt.Sprintf("act_tmp_%d", id)
}

// ValidTempTableName 校验表名是否严格符合 ^act_tmp_[1-9][0-9]*$。
//
// 存储层在执行任何动态 DDL / DML 前必须二次调用此函数，防止任意表名被拼接进 SQL。
func ValidTempTableName(name string) bool {
	return tempTableNameRe.MatchString(name)
}

// SQLColumnType 把领域字段类型映射为固定的 PostgreSQL 列类型。
func SQLColumnType(t FieldType) (string, bool) {
	switch t {
	case FieldText:
		return "TEXT", true
	case FieldInt:
		return "BIGINT", true
	case FieldFloat:
		return "DOUBLE PRECISION", true
	case FieldBool:
		return "BOOLEAN", true
	case FieldJSON:
		return "JSONB", true
	case FieldTimestamp:
		return "TIMESTAMPTZ", true
	default:
		return "", false
	}
}

// ValidateTempSchema 对动态临时表的字段定义做严格白名单校验。
func ValidateTempSchema(fields []FieldSpec) error {
	if len(fields) > MaxTempSchemaFields {
		return apperr.Errorf(apperr.CodeValidationFailed, "临时表字段数不能超过 %d 个", MaxTempSchemaFields)
	}
	seen := make(map[string]struct{}, len(fields))
	for i, f := range fields {
		if !fieldNameRe.MatchString(f.Name) {
			return apperr.Errorf(apperr.CodeValidationFailed, "第 %d 个字段名 %q 非法：仅允许小写字母开头及小写字母/数字/下划线，长度 1~32", i+1, f.Name)
		}
		if _, reserved := reservedColumns[f.Name]; reserved {
			return apperr.Errorf(apperr.CodeValidationFailed, "字段名 %q 为系统保留列，不可使用", f.Name)
		}
		if _, dup := seen[f.Name]; dup {
			return apperr.Errorf(apperr.CodeValidationFailed, "字段名 %q 重复", f.Name)
		}
		seen[f.Name] = struct{}{}

		if _, ok := SQLColumnType(f.Type); !ok {
			return apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 的类型 %q 不在允许闭集内", f.Name, f.Type)
		}
		if utf8.RuneCountInString(f.Label) > MaxFieldLabelRunes {
			return apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 的标签不能超过 %d 个字符", f.Name, MaxFieldLabelRunes)
		}
	}
	return nil
}

// ValidateRecordPayload 按 tempSchema 严格校验并归一化用户提交的记录数据。
//
// fail-closed：任何未在 fields 中声明的键一律拒绝，避免脏数据或探测字段落库。
func ValidateRecordPayload(fields []FieldSpec, data map[string]any) (map[string]any, error) {
	if err := ValidateTempSchema(fields); err != nil {
		return nil, err
	}
	byName := make(map[string]FieldSpec, len(fields))
	for _, f := range fields {
		byName[f.Name] = f
	}
	for k := range data {
		if _, ok := byName[k]; !ok {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "包含未声明的字段 %q", k)
		}
	}

	out := make(map[string]any, len(fields))
	for _, f := range fields {
		raw, exists := data[f.Name]
		if !exists || raw == nil {
			if f.Required {
				return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 为必填项", f.Name)
			}
			continue
		}

		norm, err := normalizeFieldValue(f, raw)
		if err != nil {
			return nil, err
		}
		out[f.Name] = norm
	}
	return out, nil
}

func normalizeFieldValue(f FieldSpec, raw any) (any, error) {
	switch f.Type {
	case FieldText:
		s, ok := raw.(string)
		if !ok {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 必须为字符串", f.Name)
		}
		if f.Required && s == "" {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 不能为空", f.Name)
		}
		if utf8.RuneCountInString(s) > MaxTextFieldRunes {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 长度不能超过 %d 个字符", f.Name, MaxTextFieldRunes)
		}
		return s, nil

	case FieldInt:
		v, ok := toInt64(raw)
		if !ok {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 必须为整数", f.Name)
		}
		return v, nil

	case FieldFloat:
		v, ok := toFloat64(raw)
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 必须为合法浮点数", f.Name)
		}
		return v, nil

	case FieldBool:
		b, ok := raw.(bool)
		if !ok {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 必须为布尔值", f.Name)
		}
		return b, nil

	case FieldJSON:
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 不是合法 JSON 值", f.Name)
		}
		if len(b) > MaxJSONFieldBytes {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 的 JSON 体积不能超过 %d 字节", f.Name, MaxJSONFieldBytes)
		}
		var cloned any
		if err := json.Unmarshal(b, &cloned); err != nil {
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 不是合法 JSON 值", f.Name)
		}
		return cloned, nil

	case FieldTimestamp:
		switch v := raw.(type) {
		case time.Time:
			if v.IsZero() {
				return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 时间不能为空", f.Name)
			}
			return v.UTC(), nil
		case string:
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 必须为 RFC3339 时间字符串", f.Name)
			}
			return t.UTC(), nil
		default:
			return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 必须为 RFC3339 时间字符串", f.Name)
		}

	default:
		return nil, apperr.Errorf(apperr.CodeValidationFailed, "字段 %q 的类型不受支持", f.Name)
	}
}

func toInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int:
		return int64(v), true
	case int8:
		return int64(v), true
	case int16:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case uint8:
		return int64(v), true
	case uint16:
		return int64(v), true
	case uint32:
		return int64(v), true
	case uint64:
		if v > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case float64:
		// JSON 数字反序列化进 map[string]any 时默认为 float64，必须校验为无小数部分的有限整数。
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		if v < -9223372036854775808.0 || v >= 9223372036854775808.0 {
			return 0, false
		}
		return int64(v), true
	case json.Number:
		i, err := strconv.ParseInt(v.String(), 10, 64)
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

func toFloat64(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

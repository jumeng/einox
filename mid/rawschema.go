package mid

// 原文 schema 的入参校验——上游 core/src/tool/json-schema.ts 的
// validateJsonSchemaValue 的对位移植（镜像 fec97590）。上游在调工具之前按模型
// 可见的 inputSchema 校验入参（call-runner.ts:238），不通过就回喂同一 call id
// 的错误结果、不到 handler、也不进权限确认。基座只对**带原文的工具**（einoext
// MCP 新面登记 contract.Schema.Raw）走这条路——原文就是模型可见的那一份
// schema，校验它与模型看到的一致；内置工具的参数 schema 是反射出来的（非指针
// 字段全标 required，与「零值可接受」的工具语义不符），照旧走投影子集、入参面
// 不校验 required（2026-08-29 裁决，见 validate.go）。
//
// 支持的关键字与上游一致：oneOf（恰一）/ const / enum（按 Object.is 比）/ type
// （字符串或数组）/ required / properties 递归 / additionalProperties === false /
// minLength / maxLength / minItems / maxItems + items 递归 / minimum / maximum。
// **不认** anyOf / allOf / $ref / $defs / format / pattern / multipleOf /
// default / uniqueItems（忽略，不设防）——上游也不认，这里不比上游严。
//
// 逐条行文与上游的 errors 数组逐字一致（含顺序）——对账测试拿上游实现当黄金
// 向量（testdata/oracle-tool-input-schema.json）。为此要把几处 JS 语义原样搬过来：
//   - 对象键的遍历序：整数样键按数值升序在前，其余按出现序（ECMAScript
//     OwnPropertyKeys；JSON.parse 的产物同样守这条）——所以值与 schema 都用
//     保序解码，不走 map；
//   - Object.is：对象 / 数组按引用比，两次解析出来的恒不等；-0 与 0 不等；
//   - 字符串长度按 UTF-16 码元数（JS .length），emoji 算 2；
//   - 文案里的数字按 JS 的写法（1e+21 / 1e-7 / 0.5），不是 Go 的格式。
// 不逐位对齐的只剩两处：JS 原型链的边角（属性名叫 toString 之类时 `key in
// value` 恒真）与孤立代理项的转义（Go 的解码器把它换成 U+FFFD）。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/jumeng/einox/contract"
)

// rawObject 保序对象：keys 是遍历序（已按 JS 规则排好），vals 按键取值。
type rawObject struct {
	keys []string
	vals map[string]any
}

func (o *rawObject) has(key string) bool {
	_, ok := o.vals[key]
	return ok
}

func (o *rawObject) get(key string) (any, bool) {
	v, ok := o.vals[key]
	return v, ok
}

// rawArray 保序数组。
type rawArray []any

// rawErrMax 回喂的错误条数上限（对位上游 createInputValidationError 的
// errors.slice(0, 20)）。
const rawErrMax = 20

// rawSchemaOf 参数声明里可用的原文（是 JSON 对象才算）；没有 / 解不出 → nil，
// 调用方回落投影子集。
func rawSchemaOf(sc *contract.Schema) *rawObject {
	if sc == nil || len(sc.Raw) == 0 {
		return nil
	}
	return decodeRawSchema(sc.Raw)
}

// decodeRawSchema 原文 → schema 节点；不是 JSON 对象 / 没有键 = 无约束（上游：
// 空 schema 恒合法）→ nil。
func decodeRawSchema(schema json.RawMessage) *rawObject {
	s, ok := decodeRawObject(schema)
	if !ok || len(s.keys) == 0 {
		return nil
	}
	return s
}

// RawSchemaCheck 审批前的预检：带（可解的）原文且入参不合法 → 返回校验错误
// （与 validateTool 回喂的是同一份文案）；无原文 / 原文解不出 / 入参不是合法
// JSON / 合法 → nil。给 hitl 的审批包装用——入参不合法的调用不该先出审批卡
// （对位上游：校验在权限确认之前）。坏 JSON 不归这里拦：照旧走审批，
// 批准后由 validateTool 报「参数不是合法 JSON」。
func RawSchemaCheck(sc *contract.Schema, args json.RawMessage) error {
	s := rawSchemaOf(sc)
	if s == nil {
		return nil
	}
	v, err := decodeOrderedJSON(args)
	if err != nil {
		return nil
	}
	return rawCheckError(v, s)
}

// rawCheckError 入参按原文 schema 校验，不合法 → 「参数校验未过：…」。预检与
// validateTool 共用——两处回喂的必须是同一份文案。
func rawCheckError(v any, s *rawObject) error {
	var errs []string
	validateRawNode(v, s, "$", &errs)
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("参数校验未过：%s", strings.Join(capRawErrs(errs), "；"))
}

func capRawErrs(errs []string) []string {
	if len(errs) > rawErrMax {
		return errs[:rawErrMax]
	}
	return errs
}

// validateRawArgs 对账测试的入口：入参 value 按原文 schema 校验，返回逐条错误
// （空 = 合法）。不截条数——对账比的是上游 validateJsonSchemaValue 的完整
// errors（截到 20 条是它调用方的事，由 rawCheckError 做）。
func validateRawArgs(value, schema json.RawMessage) []string {
	s := decodeRawSchema(schema)
	if s == nil {
		return nil
	}
	v, err := decodeOrderedJSON(value)
	if err != nil {
		return nil
	}
	var errs []string
	validateRawNode(v, s, "$", &errs)
	return errs
}

// —— 校验本体（逐函数对位 validateNode / validateObject / validateArray /
// validateString / validateNumber）——
//
// 上游另有一份给 UI 看的 issues（与 errors 平行收集）：缺的必填键不在
// properties 里时补一条、数组长度问题挪到元素问题之后、值约束失败时压掉 type
// 的那条……都不进 errors。这里只产出 errors，issues 面不移植。

func validateRawNode(v any, s *rawObject, path string, errs *[]string) {
	// oneOf：有一个元素不是对象，整段当没有 oneOf（上游 asSchemaArray——空数组
	// 也是「有 oneOf」）；否则恰一命中，之后不再看兄弟关键字
	if oneOf, ok := rawArr(s, "oneOf"); ok && allRawObjects(oneOf) {
		matches := 0
		for _, c := range oneOf {
			var sub []string
			validateRawNode(v, c.(*rawObject), "$", &sub)
			if len(sub) == 0 {
				matches++
			}
		}
		if matches != 1 {
			*errs = append(*errs, fmt.Sprintf("%s must match exactly one oneOf schema, matched %d", path, matches))
		}
		return
	}
	// const / enum 与 type 同时失败时两条 error 都报（上游只用 valueConstraintFailed
	// 压掉 type 的 issue，不压 error）
	if cv, ok := s.get("const"); ok && !objectIs(v, cv) {
		*errs = append(*errs, fmt.Sprintf("%s must be %s", path, jsStringify(cv)))
	}
	if ev, ok := rawArr(s, "enum"); ok && !enumHasRaw(ev, v) {
		parts := make([]string, len(ev))
		for i, item := range ev {
			parts[i] = jsStringify(item)
		}
		*errs = append(*errs, fmt.Sprintf("%s must be one of %s", path, strings.Join(parts, ", ")))
	}
	if tv, ok := s.get("type"); ok && !rawMatchesType(v, tv) {
		*errs = append(*errs, fmt.Sprintf("%s must be %s", path, jsTypeLabel(tv)))
		return
	}
	switch val := v.(type) {
	case string:
		if n, ok := rawNum(s, "minLength"); ok && float64(utf16Len(val)) < n {
			*errs = append(*errs, fmt.Sprintf("%s must be at least %s characters", path, jsNumber(n)))
		}
		if n, ok := rawNum(s, "maxLength"); ok && float64(utf16Len(val)) > n {
			*errs = append(*errs, fmt.Sprintf("%s must be at most %s characters", path, jsNumber(n)))
		}
	case json.Number:
		f := numFloat(val)
		if n, ok := rawNum(s, "minimum"); ok && f < n {
			*errs = append(*errs, fmt.Sprintf("%s must be >= %s", path, jsNumber(n)))
		}
		if n, ok := rawNum(s, "maximum"); ok && f > n {
			*errs = append(*errs, fmt.Sprintf("%s must be <= %s", path, jsNumber(n)))
		}
	case rawArray:
		if n, ok := rawNum(s, "minItems"); ok && float64(len(val)) < n {
			*errs = append(*errs, fmt.Sprintf("%s must contain at least %s items", path, jsNumber(n)))
		}
		if n, ok := rawNum(s, "maxItems"); ok && float64(len(val)) > n {
			*errs = append(*errs, fmt.Sprintf("%s must contain at most %s items", path, jsNumber(n)))
		}
		if items, ok := rawObj(s, "items"); ok {
			for i, item := range val {
				validateRawNode(item, items, fmt.Sprintf("%s[%d]", path, i), errs)
			}
		}
	case *rawObject:
		validateRawObject(val, s, path, errs)
	}
}

func validateRawObject(v, s *rawObject, path string, errs *[]string) {
	var required []string
	if rv, ok := rawArr(s, "required"); ok {
		for _, item := range rv {
			if k, ok := item.(string); ok {
				required = append(required, k)
			}
		}
	}
	props, _ := rawObj(s, "properties") // 不是对象 = 没有属性声明
	for _, k := range required {
		if !v.has(k) {
			*errs = append(*errs, fmt.Sprintf("%s.%s is required", path, k))
		}
	}
	if props != nil {
		for _, k := range props.keys { // 声明序遍历（JS Object.entries）
			val, present := v.get(k)
			if !present {
				continue // 缺键只报上面那条 is required
			}
			if ps, ok := props.vals[k].(*rawObject); ok {
				validateRawNode(val, ps, path+"."+k, errs)
			}
		}
	}
	if av, ok := s.get("additionalProperties"); ok && av == false {
		for _, k := range v.keys { // 值的键序（JS Object.keys）
			if props == nil || !props.has(k) {
				*errs = append(*errs, fmt.Sprintf("%s.%s is not allowed", path, k))
			}
		}
	}
}

// —— JS 语义 ——

// rawMatchesType 上游 matchesType：type 是数组 = 任一匹配；未知类型名 / type 不是
// 字符串也不是数组 = 不设防。
func rawMatchesType(v any, typ any) bool {
	switch t := typ.(type) {
	case rawArray:
		for _, item := range t {
			if rawMatchesType(v, item) {
				return true
			}
		}
		return false
	case string:
		switch t {
		case "array":
			_, ok := v.(rawArray)
			return ok
		case "boolean":
			_, ok := v.(bool)
			return ok
		case "integer":
			n, ok := v.(json.Number)
			return ok && jsIsInteger(numFloat(n))
		case "null":
			return v == nil
		case "number":
			n, ok := v.(json.Number)
			return ok && !math.IsInf(numFloat(n), 0)
		case "object":
			_, ok := v.(*rawObject)
			return ok
		case "string":
			_, ok := v.(string)
			return ok
		}
	}
	return true
}

func allRawObjects(arr rawArray) bool {
	for _, item := range arr {
		if _, ok := item.(*rawObject); !ok {
			return false
		}
	}
	return true
}

func enumHasRaw(enum rawArray, v any) bool {
	for _, item := range enum {
		if objectIs(v, item) {
			return true
		}
	}
	return false
}

// objectIs 上游的 Object.is：只有 JSON 标量能相等——对象 / 数组按引用比，两次
// 解析出来的恒不等；-0 与 0 不等；false 与 0 不等。数字按 double 比（两侧都是
// JS 的 number：1 与 1.0 相等，超出精确范围的大整数按舍入后的 double 比）。
func objectIs(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		fx, fy := numFloat(x), numFloat(y)
		return fx == fy && (fx != 0 || math.Signbit(fx) == math.Signbit(fy))
	}
	return false
}

// jsTypeLabel 上游 formatSchemaType：数组逐项 String() 以 " or " 连接。
func jsTypeLabel(typ any) string {
	if arr, ok := typ.(rawArray); ok {
		parts := make([]string, len(arr))
		for i, item := range arr {
			parts[i] = jsString(item)
		}
		return strings.Join(parts, " or ")
	}
	return jsString(typ)
}

// jsStringify JSON.stringify（well-formed JSON.stringify 的转义：不转义 < & >
// 与 U+2028 / U+2029——Go 的 encoding/json 默认会转，所以自己写）。
func jsStringify(v any) string {
	var b strings.Builder
	writeJSJSON(&b, v)
	return b.String()
}

func writeJSJSON(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case json.Number:
		// 非有限数 JSON.stringify 给 null——与下面 jsNumber 的 String() 语义不同
		if f := numFloat(x); math.IsInf(f, 0) {
			b.WriteString("null")
		} else {
			b.WriteString(jsNumber(f))
		}
	case string:
		b.WriteString(jsJSONString(x))
	case rawArray:
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJSJSON(b, item)
		}
		b.WriteByte(']')
	case *rawObject:
		b.WriteByte('{')
		for i, k := range x.keys {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(jsJSONString(k))
			b.WriteByte(':')
			writeJSJSON(b, x.vals[k])
		}
		b.WriteByte('}')
	}
}

func jsJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// jsString String() 的 JSON 子集：数字按 Number::toString、对象是
// "[object Object]"、数组按 join(",")（数组里的 null 印成空串，顶层的 null
// 印成 "null"）。
func jsString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return strconv.FormatBool(x)
	case json.Number:
		return jsNumber(numFloat(x))
	case string:
		return x
	case *rawObject:
		return "[object Object]"
	case rawArray:
		parts := make([]string, len(x))
		for i, item := range x {
			if item != nil {
				parts[i] = jsString(item)
			}
		}
		return strings.Join(parts, ",")
	}
	return ""
}

// jsNumber JS 的数字 → 字符串（Number::toString 的有限数分支）：≥ 1e21 与
// < 1e-6 用指数记法（1e+21 / 1e-7），其余定点、最短往返。
func jsNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0" // -0 的字符串也是 "0"
	}
	mant := strconv.FormatFloat(math.Abs(f), 'e', -1, 64) // d.ddde±XX（最短往返）
	eAt := strings.IndexByte(mant, 'e')
	digits := strings.Replace(mant[:eAt], ".", "", 1)
	exp, _ := strconv.Atoi(mant[eAt+1:])
	k := exp + 1 // 小数点前有 k 位
	var out string
	switch {
	case k > 0 && k <= 21:
		if k >= len(digits) {
			out = digits + strings.Repeat("0", k-len(digits))
		} else {
			out = digits[:k] + "." + digits[k:]
		}
	case k <= 0 && k > -6:
		out = "0." + strings.Repeat("0", -k) + digits
	default:
		out = digits[:1]
		if len(digits) > 1 {
			out += "." + digits[1:]
		}
		if exp >= 0 {
			out += "e+" + strconv.Itoa(exp)
		} else {
			out += "e-" + strconv.Itoa(-exp)
		}
	}
	if math.Signbit(f) {
		return "-" + out
	}
	return out
}

// utf16Len JS 字符串的 .length（UTF-16 码元数）。
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// jsIsInteger Number.isInteger。
func jsIsInteger(f float64) bool {
	return !math.IsInf(f, 0) && !math.IsNaN(f) && f == math.Trunc(f)
}

// numFloat json.Number → float64。超出 float64 的数 JS 解析成 ±Infinity——
// strconv 在 range 错误时同样给 ±Inf，语义对齐。
func numFloat(n json.Number) float64 {
	f, _ := n.Float64()
	return f
}

// —— 保序解码 ——

// rawMaxDepth 嵌套容器的层数上限，与 encoding/json 解进 any 的上限同值。保序
// 解码是递归的，而 json.Decoder.Token() 这条路不走它的深度检查——不设上限的
// 话，超深入参会把 goroutine 栈打穿（不可恢复）。到了上限报错，调用方的行为
// 与投影路径（json.Unmarshal 报 exceeded max depth）一致。
const rawMaxDepth = 10000

// decodeOrderedJSON 解成保序结构：对象 → *rawObject，数组 → rawArray，数字 →
// json.Number（字面量留到用时再转）。
func decodeOrderedJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeRawValue(dec, 0)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("top-level value 之后还有数据")
	}
	return v, nil
}

// decodeRawValue depth = 外层已有几个容器。
func decodeRawValue(dec *json.Decoder, depth int) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, isDelim := tok.(json.Delim)
	if !isDelim {
		return tok, nil // string / json.Number / bool / nil
	}
	if depth >= rawMaxDepth {
		return nil, errors.New("exceeded max depth")
	}
	if d == '{' {
		o := &rawObject{vals: map[string]any{}}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := decodeRawValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			k := kt.(string) // 对象键位置的 token 不是字符串时 Token() 已报错
			if _, dup := o.vals[k]; !dup {
				o.keys = append(o.keys, k)
			}
			o.vals[k] = v // 重复键：JS 取后者的值、保留首次出现的位置
		}
		if _, err := dec.Token(); err != nil { // '}'
			return nil, err
		}
		jsKeyOrder(o)
		return o, nil
	}
	arr := rawArray{}
	for dec.More() {
		v, err := decodeRawValue(dec, depth+1)
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
	}
	if _, err := dec.Token(); err != nil { // ']'
		return nil, err
	}
	return arr, nil
}

// decodeRawObject 只接受 JSON 对象（schema 节点的形态；别的 = 无约束）。
func decodeRawObject(data []byte) (*rawObject, bool) {
	v, err := decodeOrderedJSON(data)
	if err != nil {
		return nil, false
	}
	o, ok := v.(*rawObject)
	return o, ok
}

// jsKeyOrder 就地排成 JS 的 OwnPropertyKeys 序：整数样键（规范数组下标）按数值
// 升序在前，其余按出现序在后。
func jsKeyOrder(o *rawObject) {
	hasIndex := false
	for _, k := range o.keys {
		if isArrayIndex(k) {
			hasIndex = true
			break
		}
	}
	if !hasIndex {
		return
	}
	var ints, rest []string
	for _, k := range o.keys {
		if isArrayIndex(k) {
			ints = append(ints, k)
		} else {
			rest = append(rest, k)
		}
	}
	sort.Slice(ints, func(i, j int) bool { // 下标互不相同 → 不必稳定排序
		a, _ := strconv.ParseUint(ints[i], 10, 64)
		b, _ := strconv.ParseUint(ints[j], 10, 64)
		return a < b
	})
	o.keys = append(ints, rest...)
}

// isArrayIndex 规范的数组下标："0" 或无前导零的十进制、值 < 2^32−1。
func isArrayIndex(key string) bool {
	if key == "" || len(key) > 10 || key[0] < '0' || key[0] > '9' {
		return false
	}
	if len(key) > 1 && key[0] == '0' {
		return false
	}
	n, err := strconv.ParseUint(key, 10, 64)
	return err == nil && n < 4294967295
}

// —— schema 节点取值（JS 的「取出来再看类型」）——

// rawObj 键上是对象才返回（isRecord）。
func rawObj(s *rawObject, key string) (*rawObject, bool) {
	v, ok := s.get(key)
	if !ok {
		return nil, false
	}
	o, ok := v.(*rawObject)
	return o, ok
}

// rawArr 键上是数组才返回（Array.isArray；空数组也算）。
func rawArr(s *rawObject, key string) (rawArray, bool) {
	v, ok := s.get(key)
	if !ok {
		return nil, false
	}
	a, ok := v.(rawArray)
	return a, ok
}

// rawNum 键上是 JSON 数字才返回（typeof === "number"；数字字符串不算）。
func rawNum(s *rawObject, key string) (float64, bool) {
	v, ok := s.get(key)
	if !ok {
		return 0, false
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	return numFloat(n), true
}

package lucene

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/grindlemire/go-lucene/pkg/lucene/expr"
)

// CosmosDBDriver converts Lucene queries to the condition of an Azure Cosmos
// DB for NoSQL query whose documents are aliased as c
// (SELECT * FROM c WHERE <condition>).
//
// Unlike the SQL and DynamoDB drivers it never falls back to go-lucene's base
// driver: that renders double-quoted identifiers, LIKE and ? placeholders, none
// of which Cosmos accepts, so an operator this driver does not handle is an
// error rather than a query Cosmos rejects or misreads.
type CosmosDBDriver struct {
	fields map[string]FieldInfo
}

func NewCosmosDBDriver(fields []FieldInfo) (*CosmosDBDriver, error) {
	fieldMap, err := buildFieldMap(fields)
	if err != nil {
		return nil, err
	}
	return &CosmosDBDriver{fields: fieldMap}, nil
}

// cosmosParamPrefix names the query parameters this driver binds. It differs
// from the adapter's @paramN so a search condition can be combined with the
// adapter's partition key condition without renumbering either.
const cosmosParamPrefix = "@q"

// RenderCosmosSQL renders the expression as a Cosmos condition with @q1, @q2,
// ... parameters.
func (d *CosmosDBDriver) RenderCosmosSQL(e *expr.Expression) (string, []azcosmos.QueryParameter, error) {
	str, params, err := d.renderNode(e)
	if err != nil {
		return "", nil, err
	}
	return bindCosmosParams(str, params)
}

// bindCosmosParams replaces the ? placeholders the renderers emit with named
// parameters, in order. Field references are validated identifiers and the
// rendered SQL contains no literals, so every ? is a placeholder.
func bindCosmosParams(query string, params []any) (string, []azcosmos.QueryParameter, error) {
	var b strings.Builder
	b.Grow(len(query))
	named := make([]azcosmos.QueryParameter, 0, len(params))
	for i := 0; i < len(query); i++ {
		if query[i] != '?' {
			b.WriteByte(query[i])
			continue
		}
		if len(named) == len(params) {
			return "", nil, fmt.Errorf("rendered query has more placeholders than parameters")
		}
		name := fmt.Sprintf("%s%d", cosmosParamPrefix, len(named)+1)
		b.WriteString(name)
		named = append(named, azcosmos.QueryParameter{Name: name, Value: params[len(named)]})
	}
	if len(named) != len(params) {
		return "", nil, fmt.Errorf("rendered query has fewer placeholders than parameters")
	}
	return b.String(), named, nil
}

func (d *CosmosDBDriver) renderNode(e *expr.Expression) (string, []any, error) {
	if e == nil {
		return "", nil, nil
	}

	switch e.Op {
	case expr.Not, expr.MustNot:
		return d.renderNegation(e)
	case expr.Fuzzy:
		return "", nil, fmt.Errorf("fuzzy search (field:term~N) is not supported with CosmosDB; use wildcards instead (e.g., field:term*)")
	case expr.Boost:
		return "", nil, fmt.Errorf("boost operator (^) is not supported in CosmosDB filtering; it only affects ranking/scoring")
	}

	if sql, params, ok, err := renderLogicalOps(e, d.renderNode, nil); ok {
		return sql, params, err
	}

	name, ok := columnName(e.Left)
	if !ok || name == "" {
		return "", nil, fmt.Errorf("operator %s is not supported in CosmosDB search", e.Op)
	}

	switch e.Op {
	case expr.Equals:
		if isGroup(e.Right) {
			return d.renderGrouped(name, e.Right.(*expr.Expression))
		}
		return d.renderComparison(name, e.Op, e.Right)
	case expr.Greater, expr.GreaterEq, expr.Less, expr.LessEq:
		return d.renderComparison(name, e.Op, e.Right)
	case expr.Wild, expr.Like:
		return d.renderWildcard(name, e.Right)
	case expr.Range:
		return d.renderRange(name, e.Right)
	}
	return "", nil, fmt.Errorf("operator %s is not supported in CosmosDB search", e.Op)
}

// renderNegation renders NOT and -.
//
// A comparison against a missing property, or a value of another type, is
// undefined in Cosmos rather than false, and NOT undefined is still undefined,
// so a plain NOT drops the document: -status:closed would lose every document
// without a status. IIF takes the false branch for anything but true, which is
// the complement we want.
func (d *CosmosDBDriver) renderNegation(e *expr.Expression) (string, []any, error) {
	if inner, ok := nullEqualsOperand(e.Left); ok {
		name, ok := columnName(inner.Left)
		if !ok {
			return "", nil, fmt.Errorf("null check requires a field (e.g. NOT field:null)")
		}
		ref, err := cosmosFieldRef(name)
		if err != nil {
			return "", nil, err
		}
		return cosmosIsNotNull(ref), nil, nil
	}

	child, ok := e.Left.(*expr.Expression)
	if !ok {
		return "", nil, fmt.Errorf("unexpected operand type %T for %s", e.Left, e.Op)
	}
	inner, params, err := d.renderNode(child)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("IIF(%s, false, true)", inner), params, nil
}

// renderGrouped expands a grouped value list under a field, e.g.
// tenant:(a OR b) becomes (c["tenant"] = ? OR c["tenant"] = ?).
//
// go-lucene parses the group as EQUALS(field, OR(EQUALS(default, a), ...)),
// with each leaf on the parser's default field, so the field comes from the
// caller and each leaf contributes only its operator and value.
func (d *CosmosDBDriver) renderGrouped(name string, e *expr.Expression) (string, []any, error) {
	leftStr, leftParams, err := d.renderGroupedLeaf(name, e.Left)
	if err != nil {
		return "", nil, err
	}
	if e.Right == nil {
		return leftStr, leftParams, nil
	}
	rightStr, rightParams, err := d.renderGroupedLeaf(name, e.Right)
	if err != nil {
		return "", nil, err
	}

	op := " OR "
	if e.Op == expr.And {
		op = " AND "
	}
	return fmt.Sprintf("(%s%s%s)", leftStr, op, rightStr), append(leftParams, rightParams...), nil
}

// renderGroupedLeaf renders one member of a grouped value list against field
// name. A member can be a bare value rather than an expression, which means
// equality.
func (d *CosmosDBDriver) renderGroupedLeaf(name string, v any) (string, []any, error) {
	e, ok := v.(*expr.Expression)
	if !ok || e.Op == expr.Literal || e.Op == expr.Null {
		return d.renderComparison(name, expr.Equals, v)
	}
	switch e.Op {
	case expr.Or, expr.And:
		return d.renderGrouped(name, e)
	case expr.Equals, expr.Greater, expr.GreaterEq, expr.Less, expr.LessEq:
		if isGroup(e.Right) {
			return d.renderGroupedLeaf(name, e.Right)
		}
		return d.renderComparison(name, e.Op, e.Right)
	case expr.Like:
		return d.renderWildcard(name, e.Right)
	case expr.Wild:
		return d.renderWildcard(name, e)
	case expr.Range:
		return d.renderRange(name, e.Right)
	case expr.Must:
		return d.renderGroupedLeaf(name, e.Left)
	case expr.Not, expr.MustNot:
		inner, params, err := d.renderGroupedLeaf(name, e.Left)
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("IIF(%s, false, true)", inner), params, nil
	}
	return "", nil, fmt.Errorf("unsupported operator %s in grouped values for field '%s'", e.Op, name)
}

// arrayType returns the field's type when name is a multi-valued field or
// sub-field.
func (d *CosmosDBDriver) arrayType(name string) (reflect.Type, bool) {
	fieldType, known := fieldPathType(d.fields, name, jsonStringOption)
	if !known || !isArrayField(fieldType) {
		return nil, false
	}
	return fieldType, true
}

// renderComparison renders =, >, >=, < or <= on a field. On an array field
// equality means containment and the other operators are errors.
func (d *CosmosDBDriver) renderComparison(name string, op expr.Operator, right any) (string, []any, error) {
	ref, err := cosmosFieldRef(name)
	if err != nil {
		return "", nil, err
	}
	if isNullValue(right) {
		if op == expr.Equals {
			return cosmosIsNull(ref), nil, nil
		}
		return "", nil, fmt.Errorf("comparison operator %s cannot be used with null; use field:null for a null check", op)
	}

	if arrayType, isArray := d.arrayType(name); isArray {
		if op != expr.Equals {
			return "", nil, fmt.Errorf(
				"operator %s is not supported on array field '%s'; array fields support containment (%s:value), wildcards (%s:*value*) and null checks",
				op, name, name, name,
			)
		}
		elem, err := normalizeArrayElemValue(name, arrayType, extractLiteralValue(right))
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("ARRAY_CONTAINS(%s, ?)", ref), []any{cosmosParamValue(elem)}, nil
	}

	param, err := d.scalarParam(name, extractLiteralValue(right))
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("%s %s ?", ref, comparisonSymbols[op]), []any{param}, nil
}

// renderRange renders [a TO b], {a TO b} and their open-ended forms.
func (d *CosmosDBDriver) renderRange(name string, right any) (string, []any, error) {
	if _, isArray := d.arrayType(name); isArray {
		return "", nil, fmt.Errorf(
			"range queries are not supported on array field '%s'; array fields support containment (%s:value), wildcards (%s:*value*) and null checks",
			name, name, name,
		)
	}
	ref, err := cosmosFieldRef(name)
	if err != nil {
		return "", nil, err
	}
	boundary, ok := right.(*expr.RangeBoundary)
	if !ok {
		return "", nil, fmt.Errorf("invalid range expression structure: expected *expr.RangeBoundary, got %T", right)
	}
	minRaw, minOpen, err := rangeBound(boundary.Min)
	if err != nil {
		return "", nil, err
	}
	maxRaw, maxOpen, err := rangeBound(boundary.Max)
	if err != nil {
		return "", nil, err
	}
	if minOpen && maxOpen {
		return "", nil, fmt.Errorf("both range bounds cannot be wildcards")
	}

	var minParam, maxParam any
	if !minOpen {
		if minParam, err = d.scalarParam(name, minRaw); err != nil {
			return "", nil, err
		}
	}
	if !maxOpen {
		if maxParam, err = d.scalarParam(name, maxRaw); err != nil {
			return "", nil, err
		}
	}

	lower, upper := ">", "<"
	if boundary.Inclusive {
		lower, upper = ">=", "<="
	}
	switch {
	case minOpen:
		return fmt.Sprintf("%s %s ?", ref, upper), []any{maxParam}, nil
	case maxOpen:
		return fmt.Sprintf("%s %s ?", ref, lower), []any{minParam}, nil
	case boundary.Inclusive:
		return fmt.Sprintf("(%s >= ? AND %s <= ?)", ref, ref), []any{minParam, maxParam}, nil
	default:
		return fmt.Sprintf("(%s > ? AND %s < ?)", ref, ref), []any{minParam, maxParam}, nil
	}
}

// scalarParam converts raw into the JSON type the field is stored as. Cosmos
// compares strictly by type, so "5" never equals 5. A path whose type the
// model doesn't pin down, such as a key under map[string]any, is bound as a
// string, and so is time.Time, which encoding/json writes as an RFC 3339
// string.
func (d *CosmosDBDriver) scalarParam(name, raw string) (any, error) {
	fieldType, known := fieldPathType(d.fields, name, jsonStringOption)
	if !known {
		return raw, nil
	}
	elem, err := normalizeScalarValue(name, fieldType, raw)
	if err != nil {
		return nil, err
	}
	return cosmosParamValue(elem), nil
}

// cosmosParamValue returns the value to bind for a validated value. A float32
// field is bound as float32: encoding/json writes it with 32-bit precision
// (0.1), and the widened float64 (0.10000000149011612) would never equal it.
func cosmosParamValue(v elemValue) any {
	if f, ok := v.Val.(float64); ok && v.Kind == reflect.Float32 {
		return float32(f)
	}
	return v.Val
}

// renderWildcard renders a wildcard match. Matching is case-insensitive, as
// it is on the SQL adapter.
func (d *CosmosDBDriver) renderWildcard(name string, right any) (string, []any, error) {
	ref, err := cosmosFieldRef(name)
	if err != nil {
		return "", nil, err
	}
	pattern := wildcardPattern(right)

	if arrayType, isArray := d.arrayType(name); isArray {
		return renderCosmosArrayWildcard(name, ref, arrayType, pattern)
	}
	// field:* asks whether the field has a value, which any type can answer.
	if isMatchAll(pattern) {
		return cosmosIsNotNull(ref), nil, nil
	}
	if fieldType, known := fieldPathType(d.fields, name, jsonStringOption); known && derefType(fieldType).Kind() != reflect.String {
		return "", nil, fmt.Errorf("wildcard matching is not supported on non-string field '%s'", name)
	}
	return cosmosStringMatch(ref, pattern)
}

// renderCosmosArrayWildcard matches a pattern against each element of an
// array, so a pattern can't span two elements.
//
// The bare field:* form tests the whole property instead, so it keeps
// matching documents holding an empty array, as it does on the SQL adapter.
func renderCosmosArrayWildcard(name, ref string, arrayType reflect.Type, pattern string) (string, []any, error) {
	if isMatchAll(pattern) {
		return cosmosIsNotNull(ref), nil, nil
	}
	if !isStringArray(arrayType) {
		return "", nil, fmt.Errorf(
			"wildcard matching is not supported on non-string array field '%s'; use containment (%s:value)",
			name, name,
		)
	}
	cond, params, err := cosmosStringMatch("t", pattern)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("EXISTS(SELECT VALUE t FROM t IN %s WHERE %s)", ref, cond), params, nil
}

// isMatchAll reports whether pattern is only * wildcards, the "field has a
// value" form.
func isMatchAll(pattern string) bool {
	return pattern != "" && strings.Trim(pattern, "*") == ""
}

// cosmosStringMatch renders a case-insensitive wildcard match of pattern
// against ref. The forms the string functions cover use them, since Cosmos
// can serve STARTSWITH from the index; anything else is an anchored regex.
//
//	field:*         -> defined and not null
//	field:value*    -> STARTSWITH
//	field:*value    -> ENDSWITH
//	field:*value*   -> CONTAINS
//	field:value     -> STRINGEQUALS
//	field:v?l*e     -> RegexMatch
//
// A backslash-escaped \* or \? is a literal character, not a wildcard.
func cosmosStringMatch(ref, pattern string) (string, []any, error) {
	if isMatchAll(pattern) {
		return cosmosIsNotNull(ref), nil, nil
	}

	parts := parseWildcardPattern(pattern)
	middle := parts
	leading := len(middle) > 0 && middle[0].wildcard == '*'
	if leading {
		middle = middle[1:]
	}
	trailing := len(middle) > 0 && middle[len(middle)-1].wildcard == '*'
	if trailing {
		middle = middle[:len(middle)-1]
	}
	if len(middle) <= 1 && (len(middle) == 0 || middle[0].wildcard == 0) {
		value := ""
		if len(middle) == 1 {
			value = middle[0].literal
		}
		switch {
		case leading && trailing:
			return fmt.Sprintf("CONTAINS(%s, ?, true)", ref), []any{value}, nil
		case trailing:
			return fmt.Sprintf("STARTSWITH(%s, ?, true)", ref), []any{value}, nil
		case leading:
			return fmt.Sprintf("ENDSWITH(%s, ?, true)", ref), []any{value}, nil
		default:
			return fmt.Sprintf("STRINGEQUALS(%s, ?, true)", ref), []any{value}, nil
		}
	}
	return fmt.Sprintf(`RegexMatch(%s, ?, "is")`, ref), []any{wildcardRegex(pattern)}, nil
}

// wildcardPart is a run of literal text or a single unescaped wildcard.
type wildcardPart struct {
	wildcard byte // '*' or '?'; 0 for literal text
	literal  string
}

// parseWildcardPattern splits a Lucene wildcard pattern into literal runs and
// unescaped * and ? wildcards. go-lucene keeps the backslash of an escape in a
// wildcard term, so \* here is a literal asterisk.
func parseWildcardPattern(pattern string) []wildcardPart {
	var parts []wildcardPart
	var literal strings.Builder
	flush := func() {
		if literal.Len() > 0 {
			parts = append(parts, wildcardPart{literal: literal.String()})
			literal.Reset()
		}
	}
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '\\' && i+1 < len(pattern):
			i++
			literal.WriteByte(pattern[i])
		case c == '*' || c == '?':
			flush()
			parts = append(parts, wildcardPart{wildcard: c})
		default:
			literal.WriteByte(c)
		}
	}
	flush()
	return parts
}

// wildcardRegex converts a Lucene wildcard pattern to an anchored regex,
// escaping everything else so the value can't inject regex syntax.
func wildcardRegex(pattern string) string {
	var b strings.Builder
	b.WriteByte('^')
	for _, part := range parseWildcardPattern(pattern) {
		switch part.wildcard {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteByte('.')
		default:
			b.WriteString(regexp.QuoteMeta(part.literal))
		}
	}
	b.WriteByte('$')
	return b.String()
}

// cosmosIsNull matches both an explicit null and a missing property, the same
// documents SQL's IS NULL finds; IS_NULL alone skips documents that never had
// the property.
func cosmosIsNull(ref string) string {
	return fmt.Sprintf("(NOT IS_DEFINED(%s) OR IS_NULL(%s))", ref, ref)
}

func cosmosIsNotNull(ref string) string {
	return fmt.Sprintf("(IS_DEFINED(%s) AND NOT IS_NULL(%s))", ref, ref)
}

var cosmosIdentifierPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// cosmosFieldRef renders a field path as a quoted property accessor on c
// (c["address"]["city"]). Quoting keeps names that are Cosmos keywords, such
// as value, order or top, valid; validating each segment first keeps the
// quoting safe, since no segment can contain a quote or bracket.
func cosmosFieldRef(name string) (string, error) {
	segments := strings.Split(name, ".")
	for _, segment := range segments {
		if !cosmosIdentifierPattern.MatchString(segment) {
			return "", fmt.Errorf("invalid field name '%s'", name)
		}
	}
	return `c["` + strings.Join(segments, `"]["`) + `"]`, nil
}

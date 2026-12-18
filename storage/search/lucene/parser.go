package lucene

import (
	"errors"
	"fmt"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	lucene "github.com/grindlemire/go-lucene"
	"github.com/grindlemire/go-lucene/pkg/lucene/expr"
	"gorm.io/gorm/schema"
	"log/slog"
	"reflect"
	"regexp"
	"strings"
)

// Safety limits for query parsing
const (
	DefaultMaxQueryLength = 10000 // 10KB - prevents memory exhaustion
	DefaultMaxDepth       = 20    // Prevents stack overflow from deep nesting
	DefaultMaxTerms       = 100   // Prevents CPU exhaustion from complex queries
)

// ParserConfig allows customization of parser behavior and security limits.
type ParserConfig struct {
	MaxQueryLength int // 0 = use default (10000)
	MaxDepth       int // 0 = use default (20)
	MaxTerms       int // 0 = use default (100)
}

// FieldInfo describes a searchable field and its properties.
type FieldInfo struct {
	Name           string
	Column         string       // SQL column the field is stored in; empty means Name
	NoColumn       bool         // No SQL column backs the field (gorm:"-"); excluded from SQL queries only
	Type           reflect.Type // For validation only
	ImplicitSearch bool         // Whether this field is included in unfielded/implicit queries
	StringOption   bool         // json ",string" option; whether it makes the stored value a string depends on the backend's encoder
}

// Parser provides Lucene query parsing with security limits.
// Drivers are created on-demand when calling ParseToSQL or ParseToDynamoDBPartiQL.
type Parser struct {
	Fields []FieldInfo // All searchable fields

	// Security limits (configurable with safe defaults)
	MaxQueryLength int // Maximum query string length (default: 10KB)
	MaxDepth       int // Maximum nesting depth (default: 20)
	MaxTerms       int // Maximum number of terms (default: 100)

	// Field lookup maps for O(1) validation
	fieldMap map[string]FieldInfo // All fields by name
}

// NewParser creates a parser by introspecting a struct's fields.
//
// Basic usage:
//
//	parser, err := lucene.NewParser(Task{})
//
// With custom configuration:
//
//	config := &lucene.ParserConfig{
//	    MaxQueryLength: 5000,
//	    MaxDepth:       10,
//	}
//	parser, err := lucene.NewParser(Task{}, config)
//
// Auto-detection rules:
// - String fields: ImplicitSearch=true (included in unfielded queries)
// - Non-string fields (int, time.Time, uuid, etc.): ImplicitSearch=false
// - JSONB fields: ImplicitSearch=false (require field.subfield syntax)
//
// Field name extraction:
// - Uses `json` struct tag for field names
// - Skips fields without `json` tag or with `json:"-"`
// - Renders SQL against the `gorm:"column:..."` name when one is set
// - Excludes fields without a column (`gorm:"-"`, `gorm:"-:all"`) from SQL only
func NewParser(model any, config ...*ParserConfig) (*Parser, error) {
	fields, err := extractFields(model)
	if err != nil {
		return nil, err
	}

	// Build field map and validate for duplicates
	fieldMap, err := buildFieldMap(fields)
	if err != nil {
		return nil, err
	}

	// Apply config or use defaults
	maxQueryLength := DefaultMaxQueryLength
	maxDepth := DefaultMaxDepth
	maxTerms := DefaultMaxTerms

	if len(config) > 0 && config[0] != nil {
		cfg := config[0]
		if cfg.MaxQueryLength > 0 {
			maxQueryLength = cfg.MaxQueryLength
		}
		if cfg.MaxDepth > 0 {
			maxDepth = cfg.MaxDepth
		}
		if cfg.MaxTerms > 0 {
			maxTerms = cfg.MaxTerms
		}
	}

	return &Parser{
		Fields:         fields,
		MaxQueryLength: maxQueryLength,
		MaxDepth:       maxDepth,
		MaxTerms:       maxTerms,
		fieldMap:       fieldMap,
	}, nil
}

// extractFields uses reflection to extract field metadata from a struct.
func extractFields(model any) ([]FieldInfo, error) {
	t := reflect.TypeOf(model)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("expected struct, got %s", t.Kind())
	}

	var fields []FieldInfo
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)

		// Get field name from json tag
		jsonTag := field.Tag.Get("json")
		if jsonTag == "" || jsonTag == "-" {
			continue
		}

		jsonTag, jsonOptions, _ := strings.Cut(jsonTag, ",")

		gormTag := schema.ParseTagSetting(field.Tag.Get("gorm"), ";")
		ignore := strings.ToLower(strings.TrimSpace(gormTag["-"]))

		// Implicit search: only string fields
		implicitSearch := field.Type.Kind() == reflect.String

		fields = append(fields, FieldInfo{
			Name:           jsonTag,
			Column:         gormTag["COLUMN"],
			NoColumn:       ignore == "-" || ignore == "all",
			Type:           field.Type,
			ImplicitSearch: implicitSearch,
			StringOption:   hasStringOption(jsonOptions),
		})
	}

	return fields, nil
}

// buildFieldMap builds a field map from a slice of fields and validates for duplicates.
// Returns an error if duplicate field names are found.
func buildFieldMap(fields []FieldInfo) (map[string]FieldInfo, error) {
	fieldMap := make(map[string]FieldInfo, len(fields))
	for _, f := range fields {
		if existing, exists := fieldMap[f.Name]; exists {
			return nil, fmt.Errorf("duplicate field name '%s': already defined with type %v, cannot redefine with type %v", f.Name, existing.Type, f.Type)
		}
		fieldMap[f.Name] = f
	}
	return fieldMap, nil
}

// canUseNestedAccess checks if a field type supports nested access (field.subfield syntax).
func canUseNestedAccess(t reflect.Type) bool {
	// Return false for nil types
	if t == nil {
		return false
	}

	// Unwrap pointers
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	// Check type name for JSONB-like types
	name := t.Name()
	if strings.Contains(name, "JSONB") || strings.Contains(name, "JSON") {
		return true
	}

	// Maps and structs support nested access
	if t.Kind() == reflect.Map || t.Kind() == reflect.Struct {
		return true
	}

	return false
}

// isArrayField reports whether t is a multi-valued (array) column — a Postgres
// text[]/int[] or a JSON array — for which field:value means containment
// rather than scalar equality.
//
// It is the sibling of canUseNestedAccess: a type is either reachable with
// nested field.subfield access (JSONB, map, struct) or it is a flat
// multi-valued column, never both. []byte is excluded because it is a scalar
// blob (bytea), not a collection.
func isArrayField(t reflect.Type) bool {
	if t == nil {
		return false
	}

	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	// JSONB-like types, maps and structs use ->> nested access, not containment.
	if canUseNestedAccess(t) {
		return false
	}

	if t.Kind() != reflect.Slice && t.Kind() != reflect.Array {
		return false
	}

	// []byte is a scalar blob, not a collection of values.
	return t.Elem().Kind() != reflect.Uint8
}

// fieldPathType returns the Go type a field path refers to: the field's own
// type for a plain name, and for a dotted path such as meta.count the type
// reached by following struct fields by json tag and map values by the map's
// value type. ok is false when the path can't be resolved to a concrete type,
// such as a key under map[string]any, and the caller treats the value as text.
//
// A field tagged ",string" resolves to string when stringOption says the
// backend's encoder stores it as a string, since that is how it is stored.
func fieldPathType(fields map[string]FieldInfo, name string, stringOption stringOptionRule) (t reflect.Type, ok bool) {
	segments := strings.Split(name, ".")
	info, known := fields[segments[0]]
	if !known || info.Type == nil {
		return nil, false
	}
	t = info.Type
	tagged := info.StringOption
	for _, segment := range segments[1:] {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		switch t.Kind() {
		case reflect.Struct:
			field, found := jsonStructField(t, segment)
			if !found {
				return nil, false
			}
			t = field.Type
			_, options, _ := strings.Cut(field.Tag.Get("json"), ",")
			tagged = hasStringOption(options)
		case reflect.Map:
			if t.Key().Kind() != reflect.String {
				return nil, false
			}
			t = t.Elem()
			tagged = false
		default:
			return nil, false
		}
	}
	if t.Kind() == reflect.Interface {
		return nil, false
	}
	if tagged && stringOption(t) {
		return reflect.TypeOf(""), true
	}
	return t, true
}

// hasStringOption reports whether json tag options include ",string".
func hasStringOption(options string) bool {
	for option := range strings.SplitSeq(options, ",") {
		if option == "string" {
			return true
		}
	}
	return false
}

// stringOptionRule reports whether a backend's encoder stores a field of type
// t tagged ",string" as a string. Each encoder applies the option differently.
type stringOptionRule func(t reflect.Type) bool

// jsonStringOption is encoding/json's rule, used for Cosmos documents: the
// option applies to booleans and numbers, behind at most one unnamed pointer.
func jsonStringOption(t reflect.Type) bool {
	if t.Name() == "" && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind() == reflect.Bool || isNumberKind(t.Kind())
}

// dynamoDBStringOption is the attributevalue encoder's rule: the option
// applies to numbers only, behind any number of pointers, and a boolean is
// still stored as BOOL.
func dynamoDBStringOption(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return isNumberKind(t.Kind())
}

func isNumberKind(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return true
	}
	return false
}

// jsonStructField finds the field of struct type t that encoding/json writes
// under name, following its encoding rules: a field is named by its json tag
// or, with no tag name, its Go name; the exported fields of an untagged
// embedded struct, or pointer to one, are promoted even when the embedded type
// is unexported; and a shallower field hides deeper ones. Two candidates at the
// same depth leave the name unresolved, unless exactly one of them is tagged,
// since encoding/json writes neither of them in that case.
func jsonStructField(t reflect.Type, name string) (reflect.StructField, bool) {
	level := []reflect.Type{t}
	visited := map[reflect.Type]bool{}
	for len(level) > 0 {
		var matches []reflect.StructField
		var next []reflect.Type
		for _, st := range level {
			if visited[st] {
				continue
			}
			for i := 0; i < st.NumField(); i++ {
				field := st.Field(i)
				tag := field.Tag.Get("json")
				if tag == "-" {
					continue
				}
				tagName, _, _ := strings.Cut(tag, ",")
				if field.Anonymous && tagName == "" {
					embedded := field.Type
					if embedded.Kind() == reflect.Pointer {
						embedded = embedded.Elem()
					}
					if embedded.Kind() == reflect.Struct {
						next = append(next, embedded)
						continue
					}
				}
				if !field.IsExported() {
					continue
				}
				if tagName == "" {
					tagName = field.Name
				}
				if tagName == name {
					matches = append(matches, field)
				}
			}
		}
		// A type embedded twice at one depth is scanned twice, so its fields
		// conflict with each other as they do in encoding/json. Marking only
		// after the level still stops embedding cycles.
		for _, st := range level {
			visited[st] = true
		}
		if field, ok := dominantJSONField(matches); ok {
			return field, true
		}
		if len(matches) > 0 {
			return reflect.StructField{}, false
		}
		level = next
	}
	return reflect.StructField{}, false
}

// dominantJSONField picks the field encoding/json writes among same-depth
// candidates for one name: the only one, or the only tagged one.
func dominantJSONField(matches []reflect.StructField) (reflect.StructField, bool) {
	if len(matches) == 1 {
		return matches[0], true
	}
	var tagged []reflect.StructField
	for _, field := range matches {
		if tagName, _, _ := strings.Cut(field.Tag.Get("json"), ","); tagName != "" {
			tagged = append(tagged, field)
		}
	}
	if len(tagged) == 1 {
		return tagged[0], true
	}
	return reflect.StructField{}, false
}

// Precompiled regex for performance - matches Lucene operators and special syntax
var (
	// Matches field:value pattern (including JSONB like labels.category:value)
	fieldValuePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?:`)
	// Extracts field name from field:value pattern
	fieldExtractPattern = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z_][a-zA-Z0-9_]*)?):`)
	// Matches boolean operators (case-insensitive)
	booleanOperators = regexp.MustCompile(`(?i)^(AND|OR|NOT|\+|-|!)$`)
	// Matches range syntax
	rangePattern = regexp.MustCompile(`^\[.*\s+TO\s+.*\]$|^\{.*\s+TO\s+.*\}$`)
)

// InvalidFieldError represents an error when a query references a non-existent field
type InvalidFieldError struct {
	Field       string
	ValidFields []string
}

func (e *InvalidFieldError) Error() string {
	return fmt.Sprintf("invalid field '%s' in query; valid fields are: %s", e.Field, strings.Join(e.ValidFields, ", "))
}

// ParseToMap parses a Lucene query into a map representation.
// Note: This is a legacy method kept for backward compatibility.
func (p *Parser) ParseToMap(query string) (map[string]any, error) {
	if err := p.validateQuery(query); err != nil {
		return nil, err
	}

	e, err := p.parseWithImplicitSearch(query)
	if err != nil {
		return nil, err
	}

	// Convert expression to map
	return p.exprToMap(e), nil
}

// parseQueryCommon performs common parsing steps shared by ParseToSQL and ParseToDynamoDBPartiQL.
// Returns the parsed expression or an error.
func (p *Parser) parseQueryCommon(query string, queryType string) (*expr.Expression, error) {
	slog.Debug(fmt.Sprintf(`Parsing query to %s: %s`, queryType, query))

	if err := p.validateQuery(query); err != nil {
		return nil, err
	}

	// Expand implicit terms first (for validation of the full query)
	expandedQuery := p.expandImplicitTerms(query)

	// Validate all field references exist in the model
	if err := p.ValidateFields(expandedQuery); err != nil {
		return nil, err
	}

	// Parse using the library
	e, err := p.parseWithImplicitSearch(query)
	if err != nil {
		return nil, err
	}

	return e, nil
}

// ParseToSQL parses a Lucene query and converts it to SQL with parameters for the specified provider.
// Creates a SQL driver on-demand for rendering with provider-specific syntax.
// Provider should be one of: "postgresql", "mysql", "sqlite"
func (p *Parser) ParseToSQL(query string, provider string) (string, []any, error) {
	sp := p.sqlParser()
	e, err := sp.parseQueryCommon(query, "SQL")
	if err != nil {
		return "", nil, err
	}

	// Create SQL driver on-demand for the specified provider and render
	driver, err := NewSQLDriver(sp.Fields, provider)
	if err != nil {
		return "", nil, err
	}
	sql, params, err := driver.RenderParam(e)
	if err != nil {
		return "", nil, err
	}

	return sql, params, nil
}

// sqlParser returns p restricted to fields backed by a SQL column, so a
// NoColumn field is an unknown field in validation and implicit expansion.
func (p *Parser) sqlParser() *Parser {
	fields := make([]FieldInfo, 0, len(p.Fields))
	fieldMap := make(map[string]FieldInfo, len(p.Fields))
	for _, f := range p.Fields {
		if !f.NoColumn {
			fields = append(fields, f)
			fieldMap[f.Name] = f
		}
	}
	if len(fields) == len(p.Fields) {
		return p
	}
	sp := *p
	sp.Fields = fields
	sp.fieldMap = fieldMap
	return &sp
}

// ParseToDynamoDBPartiQL parses a Lucene query and converts it to DynamoDB PartiQL.
// Creates a DynamoDB driver on-demand for rendering.
func (p *Parser) ParseToDynamoDBPartiQL(query string) (string, []types.AttributeValue, error) {
	e, err := p.parseQueryCommon(query, "DynamoDB PartiQL")
	if err != nil {
		return "", nil, err
	}

	// Create DynamoDB driver on-demand and render
	driver, err := NewDynamoDBDriver(p.Fields)
	if err != nil {
		return "", nil, err
	}
	partiql, attrs, err := driver.RenderPartiQL(e)
	if err != nil {
		return "", nil, err
	}

	return partiql, attrs, nil
}

// ParseToCosmosSQL parses a Lucene query and converts it to the condition of a
// Cosmos DB for NoSQL query whose documents are aliased as c, with @q1, @q2,
// ... parameters. Creates a CosmosDB driver on-demand for rendering.
func (p *Parser) ParseToCosmosSQL(query string) (string, []azcosmos.QueryParameter, error) {
	e, err := p.parseQueryCommon(query, "CosmosDB SQL")
	if err != nil {
		return "", nil, err
	}

	driver, err := NewCosmosDBDriver(p.Fields)
	if err != nil {
		return "", nil, err
	}
	return driver.RenderCosmosSQL(e)
}

func (p *Parser) validateQuery(query string) error {
	var errs []error

	if len(query) > p.MaxQueryLength {
		errs = append(errs, fmt.Errorf("query too long: %d bytes exceeds maximum of %d bytes", len(query), p.MaxQueryLength))
	}

	depth := calculateNestingDepth(query)
	if depth > p.MaxDepth {
		errs = append(errs, fmt.Errorf("query too complex: nesting depth %d exceeds maximum of %d", depth, p.MaxDepth))
	}

	terms := countTerms(query)
	if terms > p.MaxTerms {
		errs = append(errs, fmt.Errorf("query too large: %d terms exceeds maximum of %d", terms, p.MaxTerms))
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}

func calculateNestingDepth(query string) int {
	maxDepth := 0
	currentDepth := 0
	inQuotes := false

	for i := 0; i < len(query); i++ {
		c := query[i]

		if c == '\\' && i+1 < len(query) {
			i++
			continue
		}

		if c == '"' {
			inQuotes = !inQuotes
			continue
		}

		if !inQuotes {
			switch c {
			case '(', '[', '{':
				currentDepth++
				if currentDepth > maxDepth {
					maxDepth = currentDepth
				}
			case ')', ']', '}':
				currentDepth--
			}
		}
	}

	return maxDepth
}

// countTerms counts the search terms in a query: field:value pairs, bare
// words, quoted phrases, ranges, and each value in a grouped list such as
// field:(a OR b). Boolean operators, prefixes and parentheses are not terms.
//
// Terms are separated by the characters go-lucene's lexer separates them by,
// so a query can't get past MaxTerms by joining its clauses with tabs,
// newlines, commas or semicolons. All of them are ASCII, so scanning bytes
// can't split a multibyte character.
func countTerms(query string) int {
	terms := 0
	var token strings.Builder
	var quote byte
	inRange := false

	flush := func() {
		if t := token.String(); t != "" && !isBooleanOperatorToken(t) {
			terms++
		}
		token.Reset()
	}

	for i := 0; i < len(query); i++ {
		c := query[i]
		switch {
		case c == '\\' && i+1 < len(query):
			token.WriteByte(c)
			token.WriteByte(query[i+1])
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
			token.WriteByte(c)
		case c == '"' || c == '\'':
			// A quote inside a word ends the word and starts a phrase.
			if !opensValue(token.String()) {
				flush()
			}
			quote = c
			token.WriteByte(c)
		case c == '[' || c == '{':
			inRange = true
			token.WriteByte(c)
		case c == ']' || c == '}':
			inRange = false
			token.WriteByte(c)
		case inRange:
			token.WriteByte(c)
		case c == '(':
			// A field name or prefix opening a group ("field:(", "-(") is not a
			// term itself; the values inside are.
			if t := token.String(); t != "" && opensValue(t) {
				token.Reset()
			} else {
				flush()
			}
		case c == ')' || isTermSeparator(c):
			flush()
		default:
			token.WriteByte(c)
		}
	}
	flush()

	return terms
}

// opensValue reports whether token is empty or only a field name or prefix
// ("field:", "-", "+", "!") waiting for the value that follows it.
func opensValue(token string) bool {
	return token == "" || token == "+" || token == "-" || token == "!" || strings.HasSuffix(token, ":")
}

// isTermSeparator reports whether go-lucene's lexer separates terms on c.
func isTermSeparator(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ',', ';':
		return true
	}
	return false
}

// isBooleanOperatorToken reports whether a whitespace-separated token is a
// boolean operator. go-lucene accepts AND, OR and NOT in any case.
func isBooleanOperatorToken(token string) bool {
	return strings.EqualFold(token, "AND") || strings.EqualFold(token, "OR") || strings.EqualFold(token, "NOT")
}

// ValidateFields returns InvalidFieldError if the query references non-existent fields.
func (p *Parser) ValidateFields(query string) error {
	matches := fieldExtractPattern.FindAllStringSubmatchIndex(query, -1)
	if len(matches) == 0 {
		return nil
	}

	validFields := p.getValidFieldNames()

	for _, match := range matches {
		if len(match) < 4 {
			continue
		}
		fieldStart := match[2]
		fieldEnd := match[3]

		if isInsideQuotes(query, fieldStart) {
			continue
		}

		fieldName := query[fieldStart:fieldEnd]

		if err := p.validateFieldName(fieldName); err != nil {
			return &InvalidFieldError{
				Field:       fieldName,
				ValidFields: validFields,
			}
		}
	}

	return nil
}

func isInsideQuotes(query string, pos int) bool {
	inQuotes := false
	for i := 0; i < pos && i < len(query); i++ {
		c := query[i]
		if c == '\\' && i+1 < len(query) {
			i++
			continue
		}
		if c == '"' {
			inQuotes = !inQuotes
		}
	}
	return inQuotes
}

// validateFieldName validates both simple fields (name) and nested fields (labels.category).
func (p *Parser) validateFieldName(fieldName string) error {
	if strings.Contains(fieldName, ".") {
		parts := strings.SplitN(fieldName, ".", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid field format: %s", fieldName)
		}

		baseField := parts[0]
		subField := parts[1]

		// Check for whitespace in field names (security: prevents obfuscation, OWASP A03)
		if strings.TrimSpace(baseField) != baseField {
			return fmt.Errorf("invalid field format '%s': whitespace not allowed in field names", fieldName)
		}
		if strings.TrimSpace(subField) != subField {
			return fmt.Errorf("invalid field format '%s': whitespace not allowed in field names (use 'field.subfield' not 'field. subfield')", fieldName)
		}

		// Check if base field exists
		field, exists := p.fieldMap[baseField]
		if !exists {
			return fmt.Errorf("field '%s' does not exist", baseField)
		}

		// Check if base field supports nested access
		if !canUseNestedAccess(field.Type) {
			return fmt.Errorf("field '%s' does not support nested access (field.subfield syntax); use explicit field names only", baseField)
		}

		return nil
	}

	if _, exists := p.fieldMap[fieldName]; !exists {
		return fmt.Errorf("field '%s' does not exist", fieldName)
	}

	return nil
}

func (p *Parser) getValidFieldNames() []string {
	var names []string
	for _, f := range p.Fields {
		// Add a hint for fields that support nested access
		if canUseNestedAccess(f.Type) {
			names = append(names, f.Name+".*")
		} else {
			names = append(names, f.Name)
		}
	}
	return names
}

func (p *Parser) getImplicitSearchFields() []FieldInfo {
	var fields []FieldInfo
	for _, field := range p.Fields {
		if field.ImplicitSearch {
			fields = append(fields, field)
		}
	}
	return fields
}

// isImplicitTerm returns true if token is a search term without an explicit field prefix.
func isImplicitTerm(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}

	// Check if it's a boolean operator
	if booleanOperators.MatchString(token) {
		return false
	}

	// Check if it starts with +, - or ! (required/prohibited operators)
	if hasPrefixOperator(token) {
		// Remove the prefix and check the rest
		rest := token[1:]
		if fieldValuePattern.MatchString(rest) {
			return false // It's a +field:value or -field:value
		}
		// Otherwise it's an implicit term with a +, - or ! modifier
		return true
	}

	// Check if it's a field:value pattern
	if fieldValuePattern.MatchString(token) {
		return false
	}

	// Check if it's a range query
	if rangePattern.MatchString(token) {
		return false
	}

	// Check if it's a parenthesis
	if token == "(" || token == ")" {
		return false
	}

	// Quoted strings are also implicit terms (they search across implicit search fields)
	if strings.HasPrefix(token, `"`) && strings.HasSuffix(token, `"`) {
		return true
	}

	return true
}

// expandImplicitTerms expands implicit search terms to explicit field:value patterns
// across all implicit search fields. For example:
// "paint" → "(name:*paint* OR description:*paint*)"
// "paint*" → "(name:paint* OR description:paint*)"
// '"Living Room"' → '(name:"Living Room" OR description:"Living Room")'
func (p *Parser) expandImplicitTerms(query string) string {
	implicitFields := p.getImplicitSearchFields()
	if len(implicitFields) == 0 {
		return query
	}

	// Tokenize the query while preserving structure
	tokens := tokenizeQuery(query)
	var result []string

	for _, token := range tokens {
		if isImplicitTerm(token) {
			// Check if it has a +, - or ! prefix
			prefix := ""
			term := token
			if hasPrefixOperator(token) {
				prefix = string(token[0])
				term = token[1:]
			}

			// Check if it's a quoted phrase (exact match) or already has wildcards
			searchTerm := term
			isQuotedPhrase := strings.HasPrefix(term, `"`) && strings.HasSuffix(term, `"`)
			hasWildcards := strings.Contains(term, "*") || strings.Contains(term, "?")

			// For implicit search without wildcards or quotes, use contains matching
			// This provides a better user experience for simple searches
			if !isQuotedPhrase && !hasWildcards {
				searchTerm = "*" + term + "*"
			}

			// Expand to all implicit search fields with OR
			var fieldTerms []string
			for _, field := range implicitFields {
				fieldTerms = append(fieldTerms, fmt.Sprintf("%s:%s", field.Name, searchTerm))
			}

			if len(fieldTerms) == 1 {
				result = append(result, prefix+fieldTerms[0])
			} else {
				expanded := "(" + strings.Join(fieldTerms, " OR ") + ")"
				if prefix != "" {
					expanded = prefix + expanded
				}
				result = append(result, expanded)
			}
		} else {
			result = append(result, token)
		}
	}

	return strings.Join(result, " ")
}

// hasPrefixOperator reports whether token starts with a required (+) or
// prohibited (-, !) operator.
func hasPrefixOperator(token string) bool {
	return strings.HasPrefix(token, "+") || strings.HasPrefix(token, "-") || strings.HasPrefix(token, "!")
}

// tokenizeQuery splits query into tokens, preserving quoted strings, range brackets,
// and field-grouped expressions (field:(a OR b OR null)).
// When a field: token is immediately followed by '(', the entire field:(...) construct
// is kept as a single token so that expandImplicitTerms does not incorrectly expand
// the inner terms as bare implicit search terms.
func tokenizeQuery(query string) []string {
	var tokens []string
	var current strings.Builder
	inQuotes := false
	inRange := false
	rangeDepth := 0

	for i := 0; i < len(query); i++ {
		c := query[i]

		// Handle quotes
		if c == '"' && (i == 0 || query[i-1] != '\\') {
			inQuotes = !inQuotes
			current.WriteByte(c)
			continue
		}

		// Handle range brackets
		if !inQuotes {
			if c == '[' || c == '{' {
				inRange = true
				rangeDepth++
				current.WriteByte(c)
				continue
			}
			if c == ']' || c == '}' {
				current.WriteByte(c)
				rangeDepth--
				if rangeDepth == 0 {
					inRange = false
				}
				continue
			}
		}

		// Handle spaces (token separators) when not in quotes or range
		if c == ' ' && !inQuotes && !inRange {
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
			continue
		}

		// Handle parentheses.
		// If the current buffer ends with ':' (i.e. we just finished a field name like "field:"),
		// treat the entire field:(...) grouped expression as one token so that terms inside
		// the group are not mistakenly treated as implicit search terms.
		if !inQuotes && !inRange && c == '(' {
			if current.Len() > 0 && current.String()[current.Len()-1] == ':' {
				// Consume the entire parenthesised group as part of this token.
				current.WriteByte(c)
				parenDepth := 1
				i++
				for i < len(query) && parenDepth > 0 {
					ch := query[i]
					current.WriteByte(ch)
					switch ch {
					case '(':
						parenDepth++
					case ')':
						parenDepth--
					}
					if parenDepth > 0 {
						i++
					}
				}
				// The loop exits with i pointing at the closing ')' already written.
				continue
			}
			// Standalone '(' — emit as its own token.
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
			tokens = append(tokens, string(c))
			continue
		}

		if !inQuotes && !inRange && c == ')' {
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
			tokens = append(tokens, string(c))
			continue
		}

		current.WriteByte(c)
	}

	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}

	return tokens
}

// parseWithImplicitSearch expands unfielded terms across all implicit search fields with OR.
func (p *Parser) parseWithImplicitSearch(query string) (*expr.Expression, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}

	// Expand implicit terms to explicit field:value patterns
	expandedQuery := p.expandImplicitTerms(query)

	slog.Debug("Query expansion", "original", query, "expanded", expandedQuery)

	// Get first implicit field as fallback for the parser
	fallbackField := ""
	implicitFields := p.getImplicitSearchFields()
	if len(implicitFields) > 0 {
		fallbackField = implicitFields[0].Name
	}
	if fallbackField == "" && len(p.Fields) > 0 {
		fallbackField = p.Fields[0].Name
	}

	e, err := lucene.Parse(expandedQuery, lucene.WithDefaultField(fallbackField))
	if err != nil {
		return nil, err
	}
	return inListsAsGroups(e), nil
}

// inListsAsGroups rewrites each field:(a OR b) that go-lucene parses as
// IN(field, LIST(a, b)) into EQUALS(field, OR(a, b)), the grouped form the SQL
// and DynamoDB drivers render. Each value then goes through the same leaf
// rendering as field:a: containment on an array field, the field's type
// check, and IS NULL for null. The ORs nest to the left, as (a OR b) OR c.
func inListsAsGroups(e *expr.Expression) *expr.Expression {
	if e == nil {
		return nil
	}
	if left, ok := e.Left.(*expr.Expression); ok {
		e.Left = inListsAsGroups(left)
	}
	if right, ok := e.Right.(*expr.Expression); ok {
		e.Right = inListsAsGroups(right)
	}
	if e.Op != expr.In {
		return e
	}
	list, ok := e.Right.(*expr.Expression)
	if !ok || list.Op != expr.List {
		return e
	}
	items, ok := list.Left.([]*expr.Expression)
	if !ok || len(items) == 0 {
		return e
	}
	group := items[0]
	for _, item := range items[1:] {
		group = &expr.Expression{Op: expr.Or, Left: group, Right: item}
	}
	return &expr.Expression{Op: expr.Equals, Left: e.Left, Right: group}
}

// exprToMap converts expression to map format (legacy, kept for backward compatibility).
func (p *Parser) exprToMap(e *expr.Expression) map[string]any {
	if e == nil {
		return nil
	}

	result := make(map[string]any)

	switch e.Op {
	case expr.Equals:
		if col, ok := e.Left.(expr.Column); ok {
			result[string(col)] = p.valueToAny(e.Right)
		}
	case expr.Like:
		if col, ok := e.Left.(expr.Column); ok {
			pattern := p.valueToAny(e.Right)
			result[string(col)] = map[string]any{"$like": pattern}
		}
	case expr.And, expr.Or, expr.Not:
		var children []map[string]any
		if leftExpr, ok := e.Left.(*expr.Expression); ok {
			children = append(children, p.exprToMap(leftExpr))
		}
		if rightExpr, ok := e.Right.(*expr.Expression); ok {
			children = append(children, p.exprToMap(rightExpr))
		}
		result[e.Op.String()] = children
	default:
		// For other operators, do a simple conversion
		if col, ok := e.Left.(expr.Column); ok {
			result[string(col)] = p.valueToAny(e.Right)
		}
	}

	return result
}

func (p *Parser) valueToAny(v any) any {
	switch val := v.(type) {
	case *expr.Expression:
		return p.exprToMap(val)
	case string:
		return val
	case int, float64:
		return val
	default:
		return fmt.Sprintf("%v", v)
	}
}

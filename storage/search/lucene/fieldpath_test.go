package lucene

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type pathMeta struct {
	Count    int       `json:"count"`
	Ratio    float64   `json:"ratio,omitempty"`
	Active   bool      `json:"active"`
	Label    string    `json:"label"`
	Seen     time.Time `json:"seen"`
	Tags     []string  `json:"tags"`
	Untagged int
	Hidden   int `json:"-"`
	//nolint:unused // exercises the unexported-field skip in jsonStructField
	private int
}

type pathModel struct {
	Name     string            `json:"name"`
	Meta     pathMeta          `json:"meta"`
	MetaPtr  *pathMeta         `json:"meta_ptr"`
	Limits   map[string]int    `json:"limits"`
	Labels   map[string]string `json:"labels"`
	Extra    map[string]any    `json:"extra"`
	ByID     map[int]string    `json:"by_id"`
	Embedded pathEmbedding     `json:"embedded"`
	Encoded  int               `json:"encoded,string"`
	Strs     pathStringOptions `json:"strs"`
	Total    int               `json:"total"`
	Enabled  bool              `json:"enabled,string"`
	Diamond  pathDiamond       `json:"diamond"`
}

type pathLeaf struct {
	X int `json:"x"`
}

type pathLeft struct{ pathLeaf }

type pathRight struct{ pathLeaf }

// pathDiamond embeds pathLeaf twice at the same depth, so encoding/json
// drops x as ambiguous.
type pathDiamond struct {
	pathLeft
	pathRight
}

type pathBase struct {
	Count  int    `json:"count"`
	Shadow string `json:"shadow"`
	Clash  int    `json:"clash"`
}

type pathOther struct {
	Clash  int `json:"clash"`
	Tagged int `json:"Tagged"`
}

type pathOtherUntagged struct {
	Tagged string
}

type pathDeep struct {
	pathBase
}

// pathEmbedding mirrors encoding/json's promotion rules: count is promoted
// from pathBase, the direct shadow field hides pathBase's, clash is ambiguous
// at one depth, and the tagged Tagged wins over the untagged one at the same
// depth. pathOther is promoted through an unexported pointer, as it is when
// encoding.
type pathEmbedding struct {
	pathBase
	*pathOther
	pathOtherUntagged
	Deep   pathDeep `json:"deep"`
	Shadow bool     `json:"shadow"`
}

type pathStringOptions struct {
	Count   int     `json:"count,string"`
	Ratio   float32 `json:"ratio,omitempty,string"`
	Flag    *bool   `json:"flag,string"`
	Name    string  `json:"name,string"`
	Plain   int     `json:"plain,omitempty"`
	Double  **int   `json:"double,string"` //nolint:staticcheck // encoders disagree on ",string" here; the test pins both
	Float32 float32 `json:"float32"`
	Floats  []float32
}

func TestFieldPathType(t *testing.T) {
	p, err := NewParser(pathModel{})
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}

	tests := []struct {
		path   string
		want   reflect.Type
		wantOK bool
	}{
		{"name", reflect.TypeOf(""), true},
		{"meta.count", reflect.TypeOf(0), true},
		{"meta.ratio", reflect.TypeOf(0.0), true},
		{"meta.active", reflect.TypeOf(true), true},
		{"meta.seen", reflect.TypeOf(time.Time{}), true},
		{"meta.tags", reflect.TypeOf([]string{}), true},
		{"meta.Untagged", reflect.TypeOf(0), true},
		{"meta_ptr.count", reflect.TypeOf(0), true},
		{"limits.cpu", reflect.TypeOf(0), true},
		{"labels.team", reflect.TypeOf(""), true},

		// Promoted from embedded structs, following encoding/json.
		{"embedded.count", reflect.TypeOf(0), true},
		{"embedded.shadow", reflect.TypeOf(true), true},
		{"embedded.Tagged", reflect.TypeOf(0), true},
		{"embedded.clash", nil, false},
		{"embedded.deep", reflect.TypeOf(pathDeep{}), true},
		{"embedded.pathBase", nil, false},
		{"diamond.x", nil, false},

		// encoding/json stores ",string" numbers and booleans as strings,
		// behind at most one pointer.
		{"encoded", reflect.TypeOf(""), true},
		{"enabled", reflect.TypeOf(""), true},
		{"strs.count", reflect.TypeOf(""), true},
		{"strs.ratio", reflect.TypeOf(""), true},
		{"strs.flag", reflect.TypeOf(""), true},
		{"strs.name", reflect.TypeOf(""), true},
		{"strs.plain", reflect.TypeOf(0), true},
		{"strs.double", reflect.TypeOf((**int)(nil)), true},
		// encoding/json never writes these under the given name.
		{"meta.Hidden", nil, false},
		{"meta.private", nil, false},
		{"meta.Count", nil, false},
		{"meta.missing", nil, false},
		// The model doesn't pin down these types.
		{"extra.anything", nil, false},
		{"by_id.1", nil, false},
		{"name.sub", nil, false},
		{"missing", nil, false},
		{"missing.sub", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got, ok := fieldPathType(p.fieldMap, tt.path, jsonStringOption)
			if ok != tt.wantOK || got != tt.want {
				t.Errorf("fieldPathType(%q) = %v, %v; want %v, %v", tt.path, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// Each backend's ",string" rule must agree with the encoder that writes its
// documents: encoding/json for Cosmos, attributevalue for DynamoDB.
func TestStringOptionRulesMatchEncoders(t *testing.T) {
	p, err := NewParser(pathModel{})
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}
	flag, five := true, 5
	fivePtr := &five
	var ratio float32 = 0.5
	strs := pathStringOptions{Count: 1, Ratio: ratio, Flag: &flag, Name: "n", Plain: 2, Double: &fivePtr, Float32: 0.1}
	model := pathModel{Encoded: 3, Enabled: true, Strs: strs}

	b, err := json.Marshal(model)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	item, err := attributevalue.MarshalMapWithOptions(model, func(o *attributevalue.EncoderOptions) { o.TagKey = "json" })
	if err != nil {
		t.Fatalf("attributevalue.MarshalMap: %v", err)
	}

	for _, path := range []string{"encoded", "enabled", "strs.count", "strs.ratio", "strs.flag", "strs.plain", "strs.double", "strs.float32"} {
		t.Run(path, func(t *testing.T) {
			jsonValue, dynamoValue := any(doc), types.AttributeValue(&types.AttributeValueMemberM{Value: item})
			for _, segment := range strings.Split(path, ".") {
				jsonValue = jsonValue.(map[string]any)[segment]
				dynamoValue = dynamoValue.(*types.AttributeValueMemberM).Value[segment]
			}
			_, jsonString := jsonValue.(string)
			_, dynamoString := dynamoValue.(*types.AttributeValueMemberS)

			got, _ := fieldPathType(p.fieldMap, path, jsonStringOption)
			if (got == reflect.TypeOf("")) != jsonString {
				t.Errorf("JSON rule resolves %s to %v; encoding/json wrote %#v", path, got, jsonValue)
			}
			got, _ = fieldPathType(p.fieldMap, path, dynamoDBStringOption)
			if (got == reflect.TypeOf("")) != dynamoString {
				t.Errorf("DynamoDB rule resolves %s to %v; attributevalue wrote %T", path, got, dynamoValue)
			}
		})
	}
}

// fieldPathType must agree with what encoding/json actually writes, since
// that is what both adapters store.
func TestJSONStructFieldMatchesEncodingJSON(t *testing.T) {
	b, err := json.Marshal(pathEmbedding{
		pathBase:          pathBase{Count: 1, Shadow: "hidden", Clash: 2},
		pathOther:         &pathOther{Clash: 3, Tagged: 4},
		pathOtherUntagged: pathOtherUntagged{Tagged: "untagged"},
		Shadow:            true,
	})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var written map[string]any
	if err := json.Unmarshal(b, &written); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	embedding := reflect.TypeOf(pathEmbedding{})
	for _, name := range []string{"count", "shadow", "Tagged", "clash", "pathBase", "deep"} {
		field, found := jsonStructField(embedding, name)
		value, written := written[name]
		if found != written {
			t.Errorf("jsonStructField(%q) found = %v; encoding/json wrote it: %v (%s)", name, found, written, b)
			continue
		}
		if !found {
			continue
		}
		wantKind := map[string]reflect.Kind{"count": reflect.Int, "shadow": reflect.Bool, "Tagged": reflect.Int, "deep": reflect.Struct}[name]
		if field.Type.Kind() != wantKind {
			t.Errorf("jsonStructField(%q) kind = %v; want %v (written as %#v)", name, field.Type.Kind(), wantKind, value)
		}
	}

	b, err = json.Marshal(pathDiamond{pathLeft{pathLeaf{X: 1}}, pathRight{pathLeaf{X: 2}}})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if field, found := jsonStructField(reflect.TypeOf(pathDiamond{}), "x"); found || string(b) != "{}" {
		t.Errorf("diamond: jsonStructField found %v (%v); encoding/json wrote %s", found, field.Type, b)
	}
}

// Cosmos compares strictly by type, so a typed sub-field bound as a string
// silently matched nothing.
func TestCosmosDBDriver_TypedSubFields(t *testing.T) {
	p, err := NewParser(pathModel{})
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}

	tests := []struct {
		query      string
		wantSQL    string
		wantParams []any
	}{
		{"meta.count:5", `c["meta"]["count"] = @q1`, []any{int64(5)}},
		{"meta.count:>5", `c["meta"]["count"] > @q1`, []any{int64(5)}},
		{"meta.count:[1 TO 5]", `(c["meta"]["count"] >= @q1 AND c["meta"]["count"] <= @q2)`, []any{int64(1), int64(5)}},
		{"meta.ratio:0.5", `c["meta"]["ratio"] = @q1`, []any{0.5}},
		{"meta.active:true", `c["meta"]["active"] = @q1`, []any{true}},
		{"meta_ptr.count:5", `c["meta_ptr"]["count"] = @q1`, []any{int64(5)}},
		{"limits.cpu:4", `c["limits"]["cpu"] = @q1`, []any{int64(4)}},
		{"meta.label:5", `c["meta"]["label"] = @q1`, []any{"5"}},
		{"meta.label:ab*", `STARTSWITH(c["meta"]["label"], @q1, true)`, []any{"ab"}},
		{"extra.anything:5", `c["extra"]["anything"] = @q1`, []any{"5"}},
		{"extra.anything:ab*", `STARTSWITH(c["extra"]["anything"], @q1, true)`, []any{"ab"}},
		{"embedded.count:5", `c["embedded"]["count"] = @q1`, []any{int64(5)}},
		{"embedded.shadow:true", `c["embedded"]["shadow"] = @q1`, []any{true}},
		{"encoded:5", `c["encoded"] = @q1`, []any{"5"}},
		{"strs.count:5", `c["strs"]["count"] = @q1`, []any{"5"}},
		{"strs.flag:true", `c["strs"]["flag"] = @q1`, []any{"true"}},
		{"strs.plain:5", `c["strs"]["plain"] = @q1`, []any{int64(5)}},
		{"strs.double:5", `c["strs"]["double"] = @q1`, []any{int64(5)}},
		{"enabled:true", `c["enabled"] = @q1`, []any{"true"}},
		{"strs.float32:0.1", `c["strs"]["float32"] = @q1`, []any{float32(0.1)}},
		{"strs.Floats:0.1", `ARRAY_CONTAINS(c["strs"]["Floats"], @q1)`, []any{float32(0.1)}},
		{"meta.tags:golang", `ARRAY_CONTAINS(c["meta"]["tags"], @q1)`, []any{"golang"}},
		{"meta.tags:go*", `EXISTS(SELECT VALUE t FROM t IN c["meta"]["tags"] WHERE STARTSWITH(t, @q1, true))`, []any{"go"}},
		{"meta.count:*", `(IS_DEFINED(c["meta"]["count"]) AND NOT IS_NULL(c["meta"]["count"]))`, []any{}},
		{"total:*", `(IS_DEFINED(c["total"]) AND NOT IS_NULL(c["total"]))`, []any{}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			sql, params, err := p.ParseToCosmosSQL(tt.query)
			if err != nil {
				t.Fatalf("ParseToCosmosSQL(%q): %v", tt.query, err)
			}
			if sql != tt.wantSQL {
				t.Errorf("sql = %q; want %q", sql, tt.wantSQL)
			}
			if got := cosmosValues(params); !reflect.DeepEqual(got, tt.wantParams) {
				t.Errorf("params = %#v; want %#v", got, tt.wantParams)
			}
		})
	}

	for _, query := range []string{"meta.count:abc", "meta.active:maybe", "limits.cpu:x", "meta.count:5*", "meta.seen:2024*", "total:5*", "meta.tags:>5", "embedded.count:abc", "strs.double:abc"} {
		t.Run(query, func(t *testing.T) {
			if sql, _, err := p.ParseToCosmosSQL(query); err == nil {
				t.Fatalf("ParseToCosmosSQL(%q) = %q; want an error", query, sql)
			}
		})
	}
}

// The SDK marshals a typed sub-field as an N or BOOL attribute, which never
// equals one bound as S.
func TestDynamoDBDriver_TypedSubFields(t *testing.T) {
	p, err := NewParser(pathModel{})
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}

	n := func(v string) types.AttributeValue { return &types.AttributeValueMemberN{Value: v} }
	s := func(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }
	b := func(v bool) types.AttributeValue { return &types.AttributeValueMemberBOOL{Value: v} }

	tests := []struct {
		query      string
		wantSQL    string
		wantParams []types.AttributeValue
	}{
		{"meta.count:5", `"meta"."count" = ?`, []types.AttributeValue{n("5")}},
		{"meta.count:>5", `"meta"."count" > ?`, []types.AttributeValue{n("5")}},
		{"meta.count:[1 TO 5]", `"meta"."count" BETWEEN ? AND ?`, []types.AttributeValue{n("1"), n("5")}},
		{"meta.active:true", `"meta"."active" = ?`, []types.AttributeValue{b(true)}},
		{"meta_ptr.count:5", `"meta_ptr"."count" = ?`, []types.AttributeValue{n("5")}},
		{"limits.cpu:4", `"limits"."cpu" = ?`, []types.AttributeValue{n("4")}},
		{"meta.label:5", `"meta"."label" = ?`, []types.AttributeValue{s("5")}},
		{"meta.label:ab*", `begins_with("meta"."label", ?)`, []types.AttributeValue{s("ab")}},
		{"extra.anything:5", `"extra"."anything" = ?`, []types.AttributeValue{s("5")}},
		{"labels.team:core", `"labels"."team" = ?`, []types.AttributeValue{s("core")}},
		{"embedded.count:5", `"embedded"."count" = ?`, []types.AttributeValue{n("5")}},
		{"encoded:5", `"encoded" = ?`, []types.AttributeValue{s("5")}},
		{"strs.count:5", `"strs"."count" = ?`, []types.AttributeValue{s("5")}},
		{"strs.plain:5", `"strs"."plain" = ?`, []types.AttributeValue{n("5")}},
		{"strs.double:5", `"strs"."double" = ?`, []types.AttributeValue{s("5")}},
		{"enabled:true", `"enabled" = ?`, []types.AttributeValue{b(true)}},
		{"strs.flag:true", `"strs"."flag" = ?`, []types.AttributeValue{b(true)}},
		{"meta.tags:*", `"meta"."tags" IS NOT MISSING`, []types.AttributeValue{}},
		{"meta.tags:golang", `contains("meta"."tags", ?)`, []types.AttributeValue{s("golang")}},
		{"meta.tags:(go OR rust)", `(contains("meta"."tags", ?) OR contains("meta"."tags", ?))`, []types.AttributeValue{s("go"), s("rust")}},
		{"meta.count:*", `"meta"."count" IS NOT MISSING`, []types.AttributeValue{}},
		{"total:*", `"total" IS NOT MISSING`, []types.AttributeValue{}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			sql, params, err := p.ParseToDynamoDBPartiQL(tt.query)
			if err != nil {
				t.Fatalf("ParseToDynamoDBPartiQL(%q): %v", tt.query, err)
			}
			if sql != tt.wantSQL {
				t.Errorf("partiql = %q; want %q", sql, tt.wantSQL)
			}
			if !reflect.DeepEqual(params, tt.wantParams) {
				t.Errorf("params = %#v; want %#v", params, tt.wantParams)
			}
		})
	}

	for _, query := range []string{"meta.count:abc", "meta.active:maybe", "limits.cpu:x", "meta.count:5*", "meta.seen:2024*", "total:5*", "meta.tags:>5", "meta.tags:go*"} {
		t.Run(query, func(t *testing.T) {
			if sql, _, err := p.ParseToDynamoDBPartiQL(query); err == nil {
				t.Fatalf("ParseToDynamoDBPartiQL(%q) = %q; want an error", query, sql)
			}
		})
	}
}

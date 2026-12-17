package lucene

import (
	"reflect"
	"testing"
	"time"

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
	Name    string            `json:"name"`
	Meta    pathMeta          `json:"meta"`
	MetaPtr *pathMeta         `json:"meta_ptr"`
	Limits  map[string]int    `json:"limits"`
	Labels  map[string]string `json:"labels"`
	Extra   map[string]any    `json:"extra"`
	ByID    map[int]string    `json:"by_id"`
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
			got, ok := fieldPathType(p.fieldMap, tt.path)
			if ok != tt.wantOK || got != tt.want {
				t.Errorf("fieldPathType(%q) = %v, %v; want %v, %v", tt.path, got, ok, tt.want, tt.wantOK)
			}
		})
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

	for _, query := range []string{"meta.count:abc", "meta.active:maybe", "limits.cpu:x", "meta.count:5*", "meta.seen:2024*"} {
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

	for _, query := range []string{"meta.count:abc", "meta.active:maybe", "limits.cpu:x", "meta.count:5*", "meta.seen:2024*"} {
		t.Run(query, func(t *testing.T) {
			if sql, _, err := p.ParseToDynamoDBPartiQL(query); err == nil {
				t.Fatalf("ParseToDynamoDBPartiQL(%q) = %q; want an error", query, sql)
			}
		})
	}
}

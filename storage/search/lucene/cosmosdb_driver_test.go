package lucene

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
)

type cosmosRule struct {
	Tenant    string            `json:"tenant"`
	ID        string            `json:"id"`
	Priority  int               `json:"priority"`
	Level     uint8             `json:"level"`
	Score     float64           `json:"score"`
	Enabled   bool              `json:"enabled"`
	Retries   *int              `json:"retries"`
	Owner     *string           `json:"owner"`
	CreatedAt time.Time         `json:"created_at"`
	Labels    map[string]string `json:"labels"`
	Tags      []string          `json:"tags"`
	Nums      []int             `json:"nums"`
	Value     string            `json:"value"`
	Note      string            `json:"note" gorm:"-"`
}

func cosmosParser(t *testing.T) *Parser {
	t.Helper()
	p, err := NewParser(cosmosRule{})
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}
	return p
}

func cosmosValues(params []azcosmos.QueryParameter) []any {
	out := make([]any, len(params))
	for i, p := range params {
		out[i] = p.Value
	}
	return out
}

func TestCosmosDBDriver_Render(t *testing.T) {
	p := cosmosParser(t)

	tests := []struct {
		query      string
		wantSQL    string
		wantParams []any
	}{
		// Values bind as the JSON type the field is stored as: Cosmos never
		// matches the number 80 against the string "80".
		{"priority:80", `c["priority"] = @q1`, []any{int64(80)}},
		{"priority:>80", `c["priority"] > @q1`, []any{int64(80)}},
		{"priority:<=80", `c["priority"] <= @q1`, []any{int64(80)}},
		{"level:255", `c["level"] = @q1`, []any{int64(255)}},
		{"retries:3", `c["retries"] = @q1`, []any{int64(3)}},
		{"score:1.5", `c["score"] = @q1`, []any{1.5}},
		{"enabled:true", `c["enabled"] = @q1`, []any{true}},
		{"tenant:acme", `c["tenant"] = @q1`, []any{"acme"}},
		{"tenant:42", `c["tenant"] = @q1`, []any{"42"}},
		{"owner:bob", `c["owner"] = @q1`, []any{"bob"}},
		{`created_at:"2024-01-01T00:00:00Z"`, `c["created_at"] = @q1`, []any{"2024-01-01T00:00:00Z"}},
		{"labels.team:core", `c["labels"]["team"] = @q1`, []any{"core"}},
		// value is a Cosmos keyword; the bracket accessor keeps it valid.
		{"value:x", `c["value"] = @q1`, []any{"x"}},
		// gorm tags describe SQL storage only.
		{"note:x", `c["note"] = @q1`, []any{"x"}},

		{"priority:[50 TO 100]", `(c["priority"] >= @q1 AND c["priority"] <= @q2)`, []any{int64(50), int64(100)}},
		{"priority:{50 TO 100}", `(c["priority"] > @q1 AND c["priority"] < @q2)`, []any{int64(50), int64(100)}},
		{"priority:[50 TO *]", `c["priority"] >= @q1`, []any{int64(50)}},
		{"priority:{* TO 100}", `c["priority"] < @q1`, []any{int64(100)}},
		{"id:[a TO m]", `(c["id"] >= @q1 AND c["id"] <= @q2)`, []any{"a", "m"}},

		{"priority:null", `(NOT IS_DEFINED(c["priority"]) OR IS_NULL(c["priority"]))`, []any{}},
		{"NOT tenant:null", `(IS_DEFINED(c["tenant"]) AND NOT IS_NULL(c["tenant"]))`, []any{}},
		{"-tenant:null", `(IS_DEFINED(c["tenant"]) AND NOT IS_NULL(c["tenant"]))`, []any{}},

		{"tags:golang", `ARRAY_CONTAINS(c["tags"], @q1)`, []any{"golang"}},
		{"nums:5", `ARRAY_CONTAINS(c["nums"], @q1)`, []any{int64(5)}},
		{"tags:null", `(NOT IS_DEFINED(c["tags"]) OR IS_NULL(c["tags"]))`, []any{}},

		{"tenant:acme AND priority:>5", `(c["tenant"] = @q1) AND (c["priority"] > @q2)`, []any{"acme", int64(5)}},
		{"tenant:acme OR tenant:beta", `(c["tenant"] = @q1) OR (c["tenant"] = @q2)`, []any{"acme", "beta"}},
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
			for i, param := range params {
				if want := "@q" + string(rune('1'+i)); param.Name != want {
					t.Errorf("param %d name = %q; want %q", i, param.Name, want)
				}
			}
		})
	}
}

// Wildcards are case-insensitive, as on the SQL adapter, and use the string
// functions where one fits.
func TestCosmosDBDriver_Wildcards(t *testing.T) {
	p := cosmosParser(t)

	tests := []struct {
		query      string
		wantSQL    string
		wantParams []any
	}{
		{"id:abc*", `STARTSWITH(c["id"], @q1, true)`, []any{"abc"}},
		{"id:*abc", `ENDSWITH(c["id"], @q1, true)`, []any{"abc"}},
		{"id:*abc*", `CONTAINS(c["id"], @q1, true)`, []any{"abc"}},
		{"id:*", `(IS_DEFINED(c["id"]) AND NOT IS_NULL(c["id"]))`, []any{}},
		{"owner:abc*", `STARTSWITH(c["owner"], @q1, true)`, []any{"abc"}},
		{"labels.team:co*", `STARTSWITH(c["labels"]["team"], @q1, true)`, []any{"co"}},
		{"id:a?c", `RegexMatch(c["id"], @q1, "is")`, []any{"^a.c$"}},
		{"id:a*c", `RegexMatch(c["id"], @q1, "is")`, []any{"^a.*c$"}},
		{"id:*a*b*", `RegexMatch(c["id"], @q1, "is")`, []any{"^.*a.*b.*$"}},
		// An escaped wildcard is a literal character.
		{`id:fo\*bar*`, `STARTSWITH(c["id"], @q1, true)`, []any{"fo*bar"}},
		{`id:*a\?c*`, `CONTAINS(c["id"], @q1, true)`, []any{"a?c"}},
		{`id:a\*b?c`, `RegexMatch(c["id"], @q1, "is")`, []any{`^a\*b.c$`}},

		// Array wildcards match per element, so a pattern can't span two.
		{"tags:go*", `EXISTS(SELECT VALUE t FROM t IN c["tags"] WHERE STARTSWITH(t, @q1, true))`, []any{"go"}},
		{"tags:*go*", `EXISTS(SELECT VALUE t FROM t IN c["tags"] WHERE CONTAINS(t, @q1, true))`, []any{"go"}},
		// The bare form tests the whole property, so an empty array matches.
		{"tags:*", `(IS_DEFINED(c["tags"]) AND NOT IS_NULL(c["tags"]))`, []any{}},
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
}

// An unfielded term searches every string field.
func TestCosmosDBDriver_ImplicitSearch(t *testing.T) {
	p := cosmosParser(t)

	sql, params, err := p.ParseToCosmosSQL("acme")
	if err != nil {
		t.Fatalf("ParseToCosmosSQL: %v", err)
	}
	for _, field := range []string{"tenant", "id", "value", "note"} {
		if !strings.Contains(sql, `CONTAINS(c["`+field+`"], @q`) {
			t.Errorf("sql = %q; want a CONTAINS on %s", sql, field)
		}
	}
	if strings.Count(sql, " OR ") != 3 {
		t.Errorf("sql = %q; want the fields joined by OR", sql)
	}
	for i, param := range params {
		if param.Value != "acme" {
			t.Errorf("param %d = %#v; want %q", i, param.Value, "acme")
		}
	}
}

// A comparison against a missing property is undefined in Cosmos, and NOT
// undefined is still undefined, so a plain NOT would drop documents without
// the property.
func TestCosmosDBDriver_NegationKeepsMissingProperties(t *testing.T) {
	p := cosmosParser(t)

	tests := []struct {
		query   string
		wantSQL string
	}{
		{"-tenant:acme", `IIF(c["tenant"] = @q1, false, true)`},
		{"NOT tenant:acme", `IIF(c["tenant"] = @q1, false, true)`},
		{"-tags:golang", `IIF(ARRAY_CONTAINS(c["tags"], @q1), false, true)`},
		{"id:x AND NOT tenant:acme", `(c["id"] = @q1) AND (IIF(c["tenant"] = @q2, false, true))`},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			sql, _, err := p.ParseToCosmosSQL(tt.query)
			if err != nil {
				t.Fatalf("ParseToCosmosSQL(%q): %v", tt.query, err)
			}
			if sql != tt.wantSQL {
				t.Errorf("sql = %q; want %q", sql, tt.wantSQL)
			}
		})
	}
}

// go-lucene parses tenant:(a OR b) as EQUALS(tenant, OR(...)) with each leaf on
// the default field; every leaf must render against the outer field.
func TestCosmosDBDriver_GroupedValues(t *testing.T) {
	p := cosmosParser(t)

	tests := []struct {
		query      string
		wantSQL    string
		wantParams []any
	}{
		{"tenant:(a OR b)", `(c["tenant"] = @q1 OR c["tenant"] = @q2)`, []any{"a", "b"}},
		{"tenant:(a OR b OR c)", `((c["tenant"] = @q1 OR c["tenant"] = @q2) OR c["tenant"] = @q3)`, []any{"a", "b", "c"}},
		{"priority:(1 OR 2)", `(c["priority"] = @q1 OR c["priority"] = @q2)`, []any{int64(1), int64(2)}},
		{"tenant:(a OR null)", `(c["tenant"] = @q1 OR (NOT IS_DEFINED(c["tenant"]) OR IS_NULL(c["tenant"])))`, []any{"a"}},
		{"tags:(golang OR rust)", `(ARRAY_CONTAINS(c["tags"], @q1) OR ARRAY_CONTAINS(c["tags"], @q2))`, []any{"golang", "rust"}},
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
}

// A query Cosmos can't express, or a value the field can't hold, is a
// malformed query rather than one that quietly matches nothing.
func TestCosmosDBDriver_RejectsUnsupportedQueries(t *testing.T) {
	p := cosmosParser(t)

	for _, query := range []string{
		"tenant:bob~2",
		"tenant:bob^2",
		"priority:abc",
		"priority:1.5",
		"level:256",
		"enabled:maybe",
		"score:NaN",
		"priority:5*",
		"nums:abc",
		"nums:5*",
		"tags:>5",
		"tags:[a TO b]",
		"priority:[1 TO abc]",
		"priority:>null",
		"priority:[* TO *]",
		"priority:(1 OR abc)",
		"nope:x",
	} {
		t.Run(query, func(t *testing.T) {
			if sql, _, err := p.ParseToCosmosSQL(query); err == nil {
				t.Fatalf("ParseToCosmosSQL(%q) = %q; want an error", query, sql)
			}
		})
	}
}

func TestWildcardRegexEscapesValue(t *testing.T) {
	tests := map[string]string{
		"a*":      "^a.*$",
		"a?c":     "^a.c$",
		"a.b*":    `^a\.b.*$`,
		"(x)|y*":  `^\(x\)\|y.*$`,
		"[a-z]?$": `^\[a-z\].\$$`,
		`a\*b*`:   `^a\*b.*$`,
		`a\?b?`:   `^a\?b.$`,
		`a\\b*`:   `^a\\b.*$`,
		`a\`:      `^a\\$`,
	}
	for pattern, want := range tests {
		if got := wildcardRegex(pattern); got != want {
			t.Errorf("wildcardRegex(%q) = %q; want %q", pattern, got, want)
		}
	}
}

func TestCosmosFieldRefRejectsUnsafeNames(t *testing.T) {
	for _, name := range []string{"", "a b", `a"]`, "a..b", "a.", "1a", "a-b"} {
		if ref, err := cosmosFieldRef(name); err == nil {
			t.Errorf("cosmosFieldRef(%q) = %q; want an error", name, ref)
		}
	}
	if ref, err := cosmosFieldRef("address.city"); err != nil || ref != `c["address"]["city"]` {
		t.Errorf(`cosmosFieldRef("address.city") = %q, %v; want c["address"]["city"]`, ref, err)
	}
}

func TestBindCosmosParamsRejectsMismatchedCounts(t *testing.T) {
	if _, _, err := bindCosmosParams("a = ? AND b = ?", []any{1}); err == nil {
		t.Error("more placeholders than params returned no error")
	}
	if _, _, err := bindCosmosParams("a = ?", []any{1, 2}); err == nil {
		t.Error("fewer placeholders than params returned no error")
	}
}

func TestNewCosmosDBDriverRejectsDuplicateFields(t *testing.T) {
	_, err := NewCosmosDBDriver([]FieldInfo{
		{Name: "name", Type: reflect.TypeOf("")},
		{Name: "name", Type: reflect.TypeOf(0)},
	})
	if err == nil || !strings.Contains(err.Error(), "duplicate field name") {
		t.Fatalf("err = %v; want a duplicate field name error", err)
	}
}

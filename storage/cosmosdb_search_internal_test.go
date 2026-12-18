package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	serviceErrors "github.com/tink3rlabs/magic/errors"
)

type cosmosSentQuery struct {
	Query      string `json:"query"`
	Parameters []struct {
		Name  string `json:"name"`
		Value any    `json:"value"`
	} `json:"parameters"`
}

// newCosmosSearchAdapter returns an adapter whose queries are recorded in sent
// and answered with documents.
func newCosmosSearchAdapter(t *testing.T, documents string, sent *[]cosmosSentQuery) *CosmosDBAdapter {
	t.Helper()
	return newFakeCosmosAdapter(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/" {
			// The SDK reads account properties before its first operation.
			return fakeCosmosJSON(req, `{"id":"fake","writableLocations":[],"readableLocations":[]}`), nil
		}
		var body cosmosSentQuery
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		*sent = append(*sent, body)
		return fakeCosmosJSON(req, `{"_rid":"x","Documents":`+documents+`,"_count":1}`), nil
	})
}

func TestCosmosDBSearchSendsLuceneQueryScopedToPartition(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[{"id":"1","name":"alpha"}]`, &sent)

	var page []cosmosSampleItem
	if _, err := s.SearchContext(context.Background(), &page, "id", "name:alpha", 10, "", cosmosCountPartition); err != nil {
		t.Fatalf("SearchContext: %v", err)
	}

	if len(sent) != 1 {
		t.Fatalf("sent %d queries; want 1", len(sent))
	}
	want := `SELECT * FROM c WHERE (c["name"] = @q1) AND c["pk"] = @param2 ORDER BY c["id"] ASC`
	if sent[0].Query != want {
		t.Fatalf("query = %q; want %q", sent[0].Query, want)
	}
	params := sent[0].Parameters
	if len(params) != 2 || params[0].Name != "@q1" || params[0].Value != "alpha" || params[1].Name != "@param2" || params[1].Value != "tenant-1" {
		t.Fatalf("parameters = %+v; want @q1=alpha then @param2=tenant-1", params)
	}
	if len(page) != 1 || page[0].Name != "alpha" {
		t.Fatalf("page = %+v; want the returned document", page)
	}
}

// Implicit search renders a top-level OR; without parentheses the partition
// key condition would only constrain its last branch.
func TestCosmosDBSearchKeepsOrGroupedUnderPartitionKey(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)

	var page []cosmosSampleItem
	if _, err := s.SearchContext(context.Background(), &page, "id", "alpha", 10, "", cosmosCountPartition); err != nil {
		t.Fatalf("SearchContext: %v", err)
	}

	want := `SELECT * FROM c WHERE ((CONTAINS(c["id"], @q1, true)) OR (CONTAINS(c["name"], @q2, true))) AND c["pk"] = @param3 ORDER BY c["id"] ASC`
	if sent[0].Query != want {
		t.Fatalf("query = %q; want %q", sent[0].Query, want)
	}
}

func TestCosmosDBSearchHonoursSortDirection(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)

	var page []cosmosSampleItem
	params := map[string]any{SortDirectionKey: "desc"}
	if _, err := s.SearchContext(context.Background(), &page, "name", "name:alpha", 10, "", params); err != nil {
		t.Fatalf("SearchContext: %v", err)
	}
	if !strings.HasSuffix(sent[0].Query, `ORDER BY c["name"] DESC`) {
		t.Fatalf("query = %q; want ORDER BY name DESC", sent[0].Query)
	}
}

func TestCosmosDBSearchEmptyQueryListsEverything(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[{"id":"1"}]`, &sent)

	// An empty query needs no model, so any destination still works.
	var page []map[string]any
	if _, err := s.SearchContext(context.Background(), &page, "id", "  ", 10, ""); err != nil {
		t.Fatalf("SearchContext: %v", err)
	}
	if want := `SELECT * FROM c ORDER BY c["id"] ASC`; sent[0].Query != want {
		t.Fatalf("query = %q; want %q", sent[0].Query, want)
	}
	if len(page) != 1 {
		t.Fatalf("page = %+v; want the returned document", page)
	}
}

// The query text is user input, so every parse error must reach an HTTP
// handler as a 400, and none may cost a request.
func TestCosmosDBSearchReportsInvalidQueriesAsBadRequest(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)

	for _, query := range []string{"nope:x", "name:bob~2", "name:(", `name:"unterminated`} {
		t.Run(query, func(t *testing.T) {
			var page []cosmosSampleItem
			_, err := s.SearchContext(context.Background(), &page, "id", query, 10, "")
			var badRequest *serviceErrors.BadRequest
			if !errors.As(err, &badRequest) {
				t.Fatalf("SearchContext(%q) error = %v (%T); want *errors.BadRequest", query, err, err)
			}
		})
	}
	if len(sent) != 0 {
		t.Fatalf("sent %d queries for invalid input; want none", len(sent))
	}
}

func TestCosmosDBSearchRequiresStructDestinationForQuery(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)

	for name, dest := range map[string]any{
		"slice of maps":   &[]map[string]any{},
		"non-pointer":     []cosmosSampleItem{},
		"pointer to item": &cosmosSampleItem{},
		"nil":             nil,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.SearchContext(context.Background(), dest, "id", "name:alpha", 10, "")
			if err == nil || !strings.Contains(err.Error(), "pointer to a slice of structs") {
				t.Fatalf("err = %v; want a destination error", err)
			}
		})
	}
	if len(sent) != 0 {
		t.Fatalf("sent %d queries; want none", len(sent))
	}

	var page []*cosmosSampleItem
	if _, err := s.SearchContext(context.Background(), &page, "id", "name:alpha", 10, ""); err != nil {
		t.Fatalf("slice of struct pointers: %v", err)
	}
}

func TestCosmosDBSearchRejectsInvalidSortDirection(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)

	var page []cosmosSampleItem
	params := map[string]any{SortDirectionKey: "sideways"}
	if _, err := s.SearchContext(context.Background(), &page, "id", "name:alpha", 10, "", params); err == nil {
		t.Fatal("SearchContext with an invalid sort direction returned no error")
	}
	if len(sent) != 0 {
		t.Fatalf("sent %d queries; want none", len(sent))
	}
}

func cosmosSearchWords(n int) string {
	words := make([]string, n)
	for i := range words {
		words[i] = fmt.Sprintf("w%d", i)
	}
	return strings.Join(words, " ")
}

// A search without a partition key runs on every partition, so it gets a
// lower term limit than the parser's default.
func TestCosmosDBSearchLimitsTermsAcrossPartitions(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)
	var page []cosmosSampleItem

	if _, err := s.SearchContext(context.Background(), &page, "id", cosmosSearchWords(cosmosCrossPartitionMaxTerms), 10, ""); err != nil {
		t.Fatalf("search at the limit: %v", err)
	}

	_, err := s.SearchContext(context.Background(), &page, "id", cosmosSearchWords(cosmosCrossPartitionMaxTerms+1), 10, "")
	var badRequest *serviceErrors.BadRequest
	if !errors.As(err, &badRequest) || !strings.Contains(err.Error(), "terms exceeds maximum") {
		t.Fatalf("search over the limit error = %v (%T); want a term limit *errors.BadRequest", err, err)
	}
	if len(sent) != 1 {
		t.Fatalf("sent %d queries; want only the one at the limit", len(sent))
	}

	// A partition-scoped search keeps the parser's default limit.
	if _, err := s.SearchContext(context.Background(), &page, "id", cosmosSearchWords(cosmosCrossPartitionMaxTerms+1), 10, "", cosmosCountPartition); err != nil {
		t.Fatalf("partition-scoped search over the cross-partition limit: %v", err)
	}
}

// The limit counts search terms, not boolean operators, and any whitespace
// separates terms.
func TestCosmosDBSearchTermLimitCountsTerms(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)
	var page []cosmosSampleItem

	values := make([]string, cosmosCrossPartitionMaxTerms)
	for i := range values {
		values[i] = fmt.Sprintf("name:v%d", i)
	}
	if _, err := s.SearchContext(context.Background(), &page, "id", strings.Join(values, " OR "), 10, ""); err != nil {
		t.Fatalf("%d OR'ed terms: %v", cosmosCrossPartitionMaxTerms, err)
	}

	tabbed := strings.ReplaceAll(cosmosSearchWords(cosmosCrossPartitionMaxTerms+1), " ", "\t")
	_, err := s.SearchContext(context.Background(), &page, "id", tabbed, 10, "")
	var badRequest *serviceErrors.BadRequest
	if !errors.As(err, &badRequest) {
		t.Fatalf("tab-separated search over the limit error = %v (%T); want *errors.BadRequest", err, err)
	}
	if len(sent) != 1 {
		t.Fatalf("sent %d queries; want only the OR'ed one", len(sent))
	}
}

// A page with no results must not leave a previous page's rows in dest.
func TestCosmosDBSearchEmptyPageClearsDestination(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)
	page := []cosmosSampleItem{{Id: "stale"}}
	if _, err := s.SearchContext(context.Background(), &page, "id", "name:alpha", 10, ""); err != nil {
		t.Fatalf("SearchContext: %v", err)
	}
	if len(page) != 0 {
		t.Fatalf("page = %+v; want empty", page)
	}
}

func TestCosmosDBSearchRejectsIncompletePartitionKey(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)

	var page []cosmosSampleItem
	_, err := s.SearchContext(context.Background(), &page, "id", "name:alpha", 10, "", map[string]any{"pk_field": "pk"})
	if err == nil || !strings.Contains(err.Error(), "pk_value") {
		t.Fatalf("err = %v; want a missing pk_value error", err)
	}
	if len(sent) != 0 {
		t.Fatalf("sent %d queries; want none", len(sent))
	}
}

// List shares the query builder with Search; its query text must not change.
func TestCosmosDBListQueryUnchanged(t *testing.T) {
	var sent []cosmosSentQuery
	s := newCosmosSearchAdapter(t, `[]`, &sent)

	var page []cosmosSampleItem
	if _, err := s.ListContext(context.Background(), &page, "id", map[string]any{"name": "alpha"}, 10, "", cosmosCountPartition); err != nil {
		t.Fatalf("ListContext: %v", err)
	}
	want := `SELECT * FROM c WHERE c["name"] = @param1 AND c["pk"] = @param2 ORDER BY c["id"] ASC`
	if sent[0].Query != want {
		t.Fatalf("query = %q; want %q", sent[0].Query, want)
	}
}

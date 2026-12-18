package storage

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"
	serviceErrors "github.com/tink3rlabs/magic/errors"
	"github.com/tink3rlabs/magic/logger"
	"github.com/tink3rlabs/magic/storage/search/lucene"
)

type CosmosDBAdapter struct {
	client         *azcosmos.Client
	databaseClient *azcosmos.DatabaseClient
	config         map[string]string
	databaseName   string
	// sessionTokens gives reads the session token of earlier writes. nil turns
	// tracking off, so an adapter built directly as &CosmosDBAdapter{} has it
	// off; GetCosmosDBAdapterInstance sets it up from config.
	sessionTokens *sessionTokenStore
}

var cosmosDBAdapterLock = &sync.Mutex{}
var cosmosDBAdapterInstance *CosmosDBAdapter

func GetCosmosDBAdapterInstance(config map[string]string) *CosmosDBAdapter {
	if cosmosDBAdapterInstance == nil {
		cosmosDBAdapterLock.Lock()
		defer cosmosDBAdapterLock.Unlock()
		if cosmosDBAdapterInstance == nil {
			cosmosDBAdapterInstance = &CosmosDBAdapter{config: config, sessionTokens: newCosmosSessionTokenStore(config)}
			cosmosDBAdapterInstance.OpenConnection()
		}
	}
	return cosmosDBAdapterInstance
}

func (s *CosmosDBAdapter) OpenConnection() {
	clientOptions := cosmosClientOptions(s.config)
	if len(clientOptions.PreferredRegions) > 0 {
		slog.Info("Routing CosmosDB requests to preferred regions", slog.Any("preferred_regions", clientOptions.PreferredRegions))
	}
	if clientOptions.Transport != nil { // only set by skip_tls_verify
		slog.Warn("TLS verification is disabled - use this only for local testing!")
	}

	client, databaseName, err := newCosmosClient(s.config, clientOptions, func() (azcore.TokenCredential, error) {
		return azidentity.NewDefaultAzureCredential(nil)
	})
	if err != nil {
		logger.Fatal("Failed to create CosmosDB client", slog.Any("error", err.Error()))
	}
	s.client = client
	s.databaseName = databaseName

	// Get database client
	s.databaseClient, err = s.client.NewDatabase(databaseName)
	if err != nil {
		logger.Fatal("Failed to create database client", slog.Any("error", err.Error()))
	}

	slog.Debug("Connected to CosmosDB using Azure SDK")
}

// newCosmosClient creates the Cosmos DB client described by config and returns
// it with the database name ("database", default "magic"). Authentication is
// chosen from config:
//
//   - "connection_string": the account endpoint and key from the connection string
//   - "endpoint" and "key": account key authentication
//   - "endpoint" alone: Microsoft Entra ID, using the credential from newCredential
//
// options apply to every client, so preferred regions and skip_tls_verify work
// whichever way the client authenticates.
func newCosmosClient(config map[string]string, options *azcosmos.ClientOptions, newCredential func() (azcore.TokenCredential, error)) (*azcosmos.Client, string, error) {
	databaseName := config["database"]
	if databaseName == "" {
		databaseName = "magic"
	}

	if connStr := config["connection_string"]; connStr != "" {
		client, err := azcosmos.NewClientFromConnectionString(connStr, options)
		return client, databaseName, err
	}

	endpoint := config["endpoint"]
	if endpoint == "" {
		return nil, "", fmt.Errorf("CosmosDB endpoint or connection_string is required")
	}

	if key := config["key"]; key != "" {
		// Use account key authentication
		keyCredential, err := azcosmos.NewKeyCredential(key)
		if err != nil {
			return nil, "", fmt.Errorf("failed to create key credential: %w", err)
		}
		client, err := azcosmos.NewClientWithKey(endpoint, keyCredential, options)
		return client, databaseName, err
	}

	// Use Microsoft Entra ID authentication
	credential, err := newCredential()
	if err != nil {
		return nil, "", fmt.Errorf("failed to obtain Azure credential: %w", err)
	}
	client, err := azcosmos.NewClient(endpoint, credential, options)
	return client, databaseName, err
}

// cosmosClientOptions builds the Cosmos DB client options from config.
//
// "preferred_regions" is an ordered, comma-separated list of Azure regions such
// as "West US, Central US". Since azcosmos v1.5.0 the client discovers the
// account's regions from the endpoint and, without preferred regions, routes
// requests to the account's primary region, which a workload behind a regional
// private endpoint may not be able to reach. The SDK matches names ignoring
// case and spaces, and silently ignores names that aren't account regions.
//
// "skip_tls_verify" disables TLS verification, for local testing only.
func cosmosClientOptions(config map[string]string) *azcosmos.ClientOptions {
	options := &azcosmos.ClientOptions{
		PreferredRegions: parsePreferredRegions(config["preferred_regions"]),
	}

	// Check if TLS verification should be skipped (for local testing)
	if skipTLS, _ := strconv.ParseBool(config["skip_tls_verify"]); skipTLS {
		options.Transport = &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					InsecureSkipVerify: true,
				},
			},
		}
	}
	return options
}

// parsePreferredRegions splits a comma-separated region list, keeping its
// order and dropping empty entries.
func parsePreferredRegions(value string) []string {
	var regions []string
	for _, region := range strings.Split(value, ",") {
		if region = strings.TrimSpace(region); region != "" {
			regions = append(regions, region)
		}
	}
	return regions
}

func (s *CosmosDBAdapter) Execute(statement string) error {
	return s.ExecuteContext(context.Background(), statement)
}

func (s *CosmosDBAdapter) ExecuteContext(ctx context.Context, statement string) error {
	// Azure SDK doesn't support arbitrary SQL execution like gocosmos
	// This method is kept for compatibility but will return an error
	return fmt.Errorf("Execute method not supported with Azure SDK - use specific CRUD methods instead")
}

func (s *CosmosDBAdapter) Ping() error {
	return s.PingContext(context.Background())
}

func (s *CosmosDBAdapter) PingContext(ctx context.Context) error {
	// Test connection by trying to read database properties
	_, err := s.databaseClient.Read(ctx, nil)
	return err
}

func (s *CosmosDBAdapter) GetType() StorageAdapterType {
	return COSMOSDB
}

func (s *CosmosDBAdapter) GetProvider() StorageProviders {
	return COSMOSDB_PROVIDER
}

const cosmosSessionTokenHeader = "x-ms-session-token"

// Defaults for the "session_token_ttl" and "session_token_max" config keys.
const (
	defaultSessionTokenTTL = 5 * time.Minute
	defaultSessionTokenMax = 10000
)

// newCosmosSessionTokenStore returns the store that gives reads their session
// token, or nil when the "session_tokens" config key turns tracking off.
// "session_token_ttl" (a Go duration such as "5m") and "session_token_max" (a
// number of container/partition pairs) override the defaults. A value for any
// of the three that can't be parsed (or, for the last two, isn't positive)
// logs a warning and keeps the default.
func newCosmosSessionTokenStore(config map[string]string) *sessionTokenStore {
	if v, ok := config["session_tokens"]; ok {
		if enabled, err := strconv.ParseBool(v); err != nil {
			slog.Warn("Invalid session_tokens, leaving session tracking on", slog.String("value", v))
		} else if !enabled {
			return nil
		}
	}
	store := newSessionTokenStore()
	if v, ok := config["session_token_ttl"]; ok {
		if ttl, err := time.ParseDuration(v); err == nil && ttl > 0 {
			store.ttl = ttl
		} else {
			slog.Warn("Invalid session_token_ttl, using the default", slog.String("value", v), slog.Duration("default", store.ttl))
		}
	}
	if v, ok := config["session_token_max"]; ok {
		if limit, err := strconv.Atoi(v); err == nil && limit > 0 {
			store.max = limit
		} else {
			slog.Warn("Invalid session_token_max, using the default", slog.String("value", v), slog.Int("default", store.max))
		}
	}
	return store
}

// recordSessionToken stores the session token from a write. A failed write still
// carries one in its HTTP response (for example a 409 when an SDK retry collides
// with an attempt that already landed), and that token is what lets the next read
// see the existing item.
func (s *CosmosDBAdapter) recordSessionToken(containerName string, pk string, token *string, err error) {
	if token == nil && err != nil {
		var respErr *azcore.ResponseError
		if errors.As(err, &respErr) && respErr.RawResponse != nil {
			if t := respErr.RawResponse.Header.Get(cosmosSessionTokenHeader); t != "" {
				token = &t
			}
		}
	}
	s.setSessionToken(containerName, pk, token)
}

// setSessionToken stores token for the partition. The store is created with the
// adapter; a nil store means tracking is off.
func (s *CosmosDBAdapter) setSessionToken(containerName string, pk string, token *string) {
	if s.sessionTokens == nil || token == nil || *token == "" {
		return
	}
	s.sessionTokens.set(containerName, pk, *token)
}

// applySessionToken sets the session token on a read. A read scoped to one
// partition (pk != "") gets that partition's token; a read across partitions
// gets the merged token for each partition range of the container.
func (s *CosmosDBAdapter) applySessionToken(containerName string, pk string, queryOptions *azcosmos.QueryOptions) {
	if s.sessionTokens == nil {
		return
	}
	var token string
	if pk != "" {
		token = s.sessionTokens.get(containerName, pk)
	} else {
		token = s.sessionTokens.getForContainer(containerName)
	}
	if token != "" {
		queryOptions.SessionToken = &token
	}
}

func (s *CosmosDBAdapter) GetSchemaName() string {
	return s.databaseName
}

func (s *CosmosDBAdapter) CreateSchema() error {
	// In CosmosDB, databases are created at the account level
	// This method is mainly for compatibility
	return nil
}

func (s *CosmosDBAdapter) CreateMigrationTable() error {
	// CosmosDB doesn't have traditional tables, containers are created dynamically
	// Migration tracking would need to be implemented differently
	return fmt.Errorf("CosmosDB CreateMigrationTable is not supported - migrations should be handled at application level")
}

func (s *CosmosDBAdapter) UpdateMigrationTable(id int, name string, desc string) error {
	return fmt.Errorf("CosmosDB UpdateMigrationTable is not supported")
}

func (s *CosmosDBAdapter) GetLatestMigration() (int, error) {
	return -1, fmt.Errorf("CosmosDB GetLatestMigration is not supported")
}

// nonEmptyString asserts v is a non-empty string. This adapter only builds
// string partition keys and item ids; a bare type assert panics on int/nil values.
func nonEmptyString(v any, what string) (string, error) {
	s, ok := v.(string)
	if !ok || s == "" {
		return "", fmt.Errorf("%s must be a non-empty string", what)
	}
	return s, nil
}

func (s *CosmosDBAdapter) Create(item any, params ...map[string]any) error {
	return s.CreateContext(context.Background(), item, params...)
}

func (s *CosmosDBAdapter) CreateContext(ctx context.Context, item any, params ...map[string]any) error {
	// Extract provider-specific parameters
	paramMap := extractParams(params...)

	// Convert item to map to work with individual fields
	itemMap := s.itemToMap(item)

	// Ensure id field exists and is a non-empty string before touching the client
	idVal, exists := itemMap["id"]
	if !exists {
		return fmt.Errorf("item must have an id field")
	}
	if _, err := nonEmptyString(idVal, "item id"); err != nil {
		return err
	}

	containerName := s.getContainerName(item)
	containerClient, err := s.databaseClient.NewContainer(containerName)
	if err != nil {
		return fmt.Errorf("failed to create container client: %v", err)
	}

	// Build partition key from params if provided
	if pk, err := s.buildPartitionKey(paramMap); err != nil {
		return fmt.Errorf("failed to build partition key: %v", err)
	} else if pk != "" {
		// Set the partition key value in the item
		pkFieldName := s.getPartitionKeyFieldName(paramMap)
		itemMap[pkFieldName] = pk
	} else if _, exists := itemMap["pk"]; !exists {
		// If no partition key is provided and item doesn't have pk, use id as partition key
		if id, exists := itemMap["id"]; exists {
			itemMap["pk"] = id
		}
	}

	// Marshal item to JSON
	itemBytes, err := json.Marshal(itemMap)
	if err != nil {
		return fmt.Errorf("failed to marshal item: %v", err)
	}

	// Get the partition key value from the item
	pkFieldName := s.getPartitionKeyFieldName(paramMap)
	pk, exists := itemMap[pkFieldName]
	if !exists {
		// Fallback to "pk" field if custom field doesn't exist
		pk, exists = itemMap["pk"]
	}
	if !exists {
		return fmt.Errorf("partition key field '%s' not found in item", pkFieldName)
	}
	pkValue, ok := pk.(string)
	if !ok {
		return fmt.Errorf("partition key must be a string")
	}

	// Create partition key
	partitionKey := azcosmos.NewPartitionKeyString(pkValue)

	// Create item
	response, err := containerClient.CreateItem(ctx, partitionKey, itemBytes, nil)
	s.recordSessionToken(containerName, pkValue, response.SessionToken, err)
	if err != nil {
		return fmt.Errorf("failed to create item: %v", err)
	}

	return nil
}

func (s *CosmosDBAdapter) Get(dest any, filter map[string]any, params ...map[string]any) error {
	return s.GetContext(context.Background(), dest, filter, params...)
}

func (s *CosmosDBAdapter) GetContext(ctx context.Context, dest any, filter map[string]any, params ...map[string]any) error {
	if len(filter) == 0 {
		return fmt.Errorf("filtering is required when getting a resource")
	}

	// Extract provider-specific parameters
	paramMap := extractParams(params...)

	containerName := s.getContainerName(dest)
	containerClient, err := s.databaseClient.NewContainer(containerName)
	if err != nil {
		return fmt.Errorf("failed to create container client: %v", err)
	}

	// Build query
	query := "SELECT * FROM c"
	conditions := []string{}
	queryParams := []azcosmos.QueryParameter{}

	paramIndex := 1
	for key, value := range filter {
		ref, err := cosmosFilterRef(key)
		if err != nil {
			return err
		}
		condition, params := cosmosEquals(ref, value, &paramIndex)
		conditions = append(conditions, condition)
		queryParams = append(queryParams, params...)
	}

	// Add partition key condition if provided in params
	pk, err := s.buildPartitionKey(paramMap)
	if err != nil {
		return fmt.Errorf("failed to build partition key: %v", err)
	}
	if pk != "" {
		pkRef, err := s.partitionKeyRef(paramMap)
		if err != nil {
			return err
		}
		paramName := fmt.Sprintf("@param%d", paramIndex)
		conditions = append(conditions, fmt.Sprintf("%s = %s", pkRef, paramName))
		queryParams = append(queryParams, azcosmos.QueryParameter{
			Name:  paramName,
			Value: pk,
		})
	}

	// Add WHERE clause if we have conditions
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	// Set up query options with parameters
	queryOptions := &azcosmos.QueryOptions{
		QueryParameters: queryParams,
	}
	s.applySessionToken(containerName, pk, queryOptions)

	// Execute query
	page, err := s.executeQuery(ctx, containerClient, query, paramMap, queryOptions)
	if err != nil {
		return fmt.Errorf("failed to execute query: %v", err)
	}

	if len(page.Items) == 0 {
		return ErrNotFound
	}

	// Unmarshal first result
	err = json.Unmarshal(page.Items[0], dest)
	if err != nil {
		return fmt.Errorf("failed to unmarshal result: %v", err)
	}

	return nil
}

func (s *CosmosDBAdapter) Update(item any, filter map[string]any, params ...map[string]any) error {
	return s.UpdateContext(context.Background(), item, filter, params...)
}

func (s *CosmosDBAdapter) UpdateContext(ctx context.Context, item any, filter map[string]any, params ...map[string]any) error {
	if len(filter) == 0 {
		return fmt.Errorf("filtering is required when updating a resource")
	}

	// Extract provider-specific parameters
	paramMap := extractParams(params...)

	containerName := s.getContainerName(item)
	containerClient, err := s.databaseClient.NewContainer(containerName)
	if err != nil {
		return fmt.Errorf("failed to create container client: %v", err)
	}

	// First get the item to update
	itemType := reflect.TypeOf(item)
	if itemType.Kind() == reflect.Pointer {
		itemType = itemType.Elem()
	}
	existingItem := reflect.New(itemType).Interface()

	err = s.GetContext(ctx, existingItem, filter, params...)
	if err != nil {
		return err
	}

	// Convert existing item to map for merging
	existingItemMap := s.itemToMap(existingItem)

	// Merge with new item
	itemMap := s.itemToMap(item)
	for key, value := range itemMap {
		existingItemMap[key] = value
	}

	// Update timestamp
	existingItemMap["_ts"] = time.Now().Unix()

	// Ensure id and pk fields exist
	id, exists := existingItemMap["id"]
	if !exists {
		return fmt.Errorf("item does not have an id field")
	}

	// Get the partition key field name
	pkFieldName := s.getPartitionKeyFieldName(paramMap)

	// Get or set the partition key value
	pk, exists := existingItemMap[pkFieldName]
	if !exists {
		// Check if partition key is provided in params
		if paramPk, err := s.buildPartitionKey(paramMap); err != nil {
			return fmt.Errorf("failed to build partition key: %v", err)
		} else if paramPk != "" {
			pk = paramPk
			existingItemMap[pkFieldName] = pk
		} else {
			// Fallback to "pk" field or id
			if fallbackPk, exists := existingItemMap["pk"]; exists {
				pk = fallbackPk
				existingItemMap[pkFieldName] = pk
			} else {
				pk = id
				existingItemMap[pkFieldName] = pk
			}
		}
	}

	// Marshal updated item
	itemBytes, err := json.Marshal(existingItemMap)
	if err != nil {
		return fmt.Errorf("failed to marshal item: %v", err)
	}

	idStr, err := nonEmptyString(id, "item id")
	if err != nil {
		return err
	}
	pkStr, ok := pk.(string)
	if !ok {
		return fmt.Errorf("partition key must be a string")
	}

	// Create partition key
	partitionKey := azcosmos.NewPartitionKeyString(pkStr)

	// Update item
	response, err := containerClient.ReplaceItem(ctx, partitionKey, idStr, itemBytes, nil)
	s.recordSessionToken(containerName, pkStr, response.SessionToken, err)
	if err != nil {
		return fmt.Errorf("failed to update item: %v", err)
	}

	return nil
}

func (s *CosmosDBAdapter) Delete(item any, filter map[string]any, params ...map[string]any) error {
	return s.DeleteContext(context.Background(), item, filter, params...)
}

func (s *CosmosDBAdapter) DeleteContext(ctx context.Context, item any, filter map[string]any, params ...map[string]any) error {
	idVal, ok := filter["id"]
	if !ok {
		return errors.New("an id filter is required when deleting a resource")
	}
	id, ok := idVal.(string)
	if !ok || id == "" {
		return errors.New("delete filter id must be a non-empty string")
	}

	// Extract provider-specific parameters
	paramMap := extractParams(params...)

	// Resolve partition key before touching the client so bad filters
	// fail without a network round-trip.
	pk, err := s.buildPartitionKey(paramMap)
	if err != nil {
		return fmt.Errorf("failed to build partition key: %v", err)
	}
	if pk == "" {
		if filterPk, exists := filter["pk"]; exists {
			pkStr, ok := filterPk.(string)
			if !ok {
				return errors.New("delete filter pk must be a string")
			}
			pk = pkStr
		} else {
			pk = id
		}
	}

	containerName := s.getContainerName(item)
	containerClient, err := s.databaseClient.NewContainer(containerName)
	if err != nil {
		return fmt.Errorf("failed to create container client: %v", err)
	}

	partitionKey := azcosmos.NewPartitionKeyString(pk)

	// Delete item
	response, err := containerClient.DeleteItem(ctx, partitionKey, id, nil)
	s.recordSessionToken(containerName, pk, response.SessionToken, err)
	if err != nil {
		return fmt.Errorf("failed to delete item: %v", err)
	}

	return nil
}

func (s *CosmosDBAdapter) List(dest any, sortKey string, filter map[string]any, limit int, cursor string, params ...map[string]any) (string, error) {
	return s.ListContext(context.Background(), dest, sortKey, filter, limit, cursor, params...)
}

func (s *CosmosDBAdapter) ListContext(ctx context.Context, dest any, sortKey string, filter map[string]any, limit int, cursor string, params ...map[string]any) (string, error) {
	// Extract sort direction from params
	paramMap := extractParams(params...)
	sortDirection, err := extractSortDirection(paramMap)
	if err != nil {
		return "", fmt.Errorf("failed to list: %w", err)
	}

	paramIndex := 1
	where, whereParams, err := s.buildFilter(filter, &paramIndex)
	if err != nil {
		return "", err
	}
	return s.executePaginatedQuery(ctx, dest, sortKey, sortDirection, limit, cursor, where, whereParams, params...)
}

func (s *CosmosDBAdapter) Search(dest any, sortKey string, query string, limit int, cursor string, params ...map[string]any) (string, error) {
	return s.SearchContext(context.Background(), dest, sortKey, query, limit, cursor, params...)
}

// cosmosCrossPartitionMaxTerms caps the terms in a search that has no
// partition key. Such a query runs on every partition and its CONTAINS and
// RegexMatch conditions can't use the index, so each term is billed against
// every document, and a large query can throttle the container for every
// other caller.
const cosmosCrossPartitionMaxTerms = 20

// SearchContext returns a page of the items in dest's container that match the
// Lucene query. An empty query matches every item. dest must be a pointer to a
// slice of structs when query is not empty: the struct's json tags define the
// fields the query can reference. Without pk_field and pk_value, a query may
// have at most cosmosCrossPartitionMaxTerms terms.
func (s *CosmosDBAdapter) SearchContext(ctx context.Context, dest any, sortKey string, query string, limit int, cursor string, params ...map[string]any) (string, error) {
	paramMap := extractParams(params...)
	sortDirection, err := extractSortDirection(paramMap)
	if err != nil {
		return "", fmt.Errorf("failed to search: %w", err)
	}

	var where string
	var whereParams []azcosmos.QueryParameter
	if strings.TrimSpace(query) != "" {
		model, err := cosmosSearchModel(dest)
		if err != nil {
			return "", err
		}
		pk, err := s.buildPartitionKey(paramMap)
		if err != nil {
			return "", fmt.Errorf("failed to build partition key: %v", err)
		}
		var config *lucene.ParserConfig
		if pk == "" {
			config = &lucene.ParserConfig{MaxTerms: cosmosCrossPartitionMaxTerms}
		}
		parser, err := lucene.NewParser(model, config)
		if err != nil {
			return "", err
		}
		where, whereParams, err = parser.ParseToCosmosSQL(query)
		if err != nil {
			// Every error from parsing and rendering comes from the query text, so
			// report it as a client error.
			slog.Error("Filter parsing failed", "error", err)
			return "", &serviceErrors.BadRequest{Message: err.Error()}
		}
		// The condition can be a top-level OR, which would otherwise bind
		// looser than the AND that joins it to the partition key condition.
		where = "(" + where + ")"
	}

	return s.executePaginatedQuery(ctx, dest, sortKey, sortDirection, limit, cursor, where, whereParams, params...)
}

// cosmosSearchModel returns a zero value of the struct dest holds, for the
// parser to read the searchable fields from.
func cosmosSearchModel(dest any) (any, error) {
	t := reflect.TypeOf(dest)
	if t == nil || t.Kind() != reflect.Pointer || t.Elem().Kind() != reflect.Slice {
		return nil, fmt.Errorf("search destination must be a pointer to a slice of structs, got %T", dest)
	}
	elem := t.Elem().Elem()
	for elem.Kind() == reflect.Pointer {
		elem = elem.Elem()
	}
	if elem.Kind() != reflect.Struct {
		return nil, fmt.Errorf("search destination must be a pointer to a slice of structs, got %T", dest)
	}
	return reflect.New(elem).Elem().Interface(), nil
}

func (s *CosmosDBAdapter) Count(dest any, filter map[string]any, params ...map[string]any) (int64, error) {
	return s.CountContext(context.Background(), dest, filter, params...)
}

// CountContext returns the number of documents in dest's partition that match
// filter. It runs a server-side aggregate (SELECT VALUE COUNT(1)), so no
// documents are transferred. An empty filter counts every document in the
// partition.
//
// pk_field and pk_value must be passed through params. The azcosmos SDK does
// not support cross-partition aggregates (the gateway rejects them), so an
// unscoped count returns an error instead of a wrong or failing query.
func (s *CosmosDBAdapter) CountContext(ctx context.Context, dest any, filter map[string]any, params ...map[string]any) (int64, error) {
	if dest == nil {
		return 0, fmt.Errorf("a destination is required to count resources")
	}

	// Build and validate the query before touching the client so that bad
	// input fails without any network I/O.
	query, queryParams, pk, err := s.buildCountQuery(filter, extractParams(params...))
	if err != nil {
		return 0, err
	}

	containerName := s.getContainerName(dest)
	containerClient, err := s.databaseClient.NewContainer(containerName)
	if err != nil {
		return 0, fmt.Errorf("failed to create container client: %w", err)
	}

	queryOptions := &azcosmos.QueryOptions{
		QueryParameters: queryParams,
	}
	s.applySessionToken(containerName, pk, queryOptions)

	pager := containerClient.NewQueryItemsPager(query, azcosmos.NewPartitionKeyString(pk), queryOptions)
	return sumCountPages(ctx, pager)
}

// sumCountPages adds up the COUNT values from every page rather than trusting
// the first one, so a count that is split across pages is never under-reported.
func sumCountPages(ctx context.Context, pager *runtime.Pager[azcosmos.QueryItemsResponse]) (int64, error) {
	var total int64
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return 0, fmt.Errorf("failed to execute count query: %w", err)
		}
		for _, raw := range page.Items {
			var n int64
			if err := json.Unmarshal(raw, &n); err != nil {
				return 0, fmt.Errorf("failed to parse count result: %w", err)
			}
			total += n
		}
	}
	return total, nil
}

// buildCountQuery builds the COUNT statement and its parameters, always scoped
// to the partition given by pk_field / pk_value, and returns the partition key
// value to run it against.
func (s *CosmosDBAdapter) buildCountQuery(filter map[string]any, paramMap map[string]any) (string, []azcosmos.QueryParameter, string, error) {
	pk, err := s.buildPartitionKey(paramMap)
	if err != nil {
		return "", nil, "", fmt.Errorf("failed to build partition key: %w", err)
	}
	if pk == "" {
		return "", nil, "", fmt.Errorf("cosmosdb count requires a non-empty pk_field and pk_value")
	}
	pkRef, err := s.partitionKeyRef(paramMap)
	if err != nil {
		return "", nil, "", err
	}

	query := "SELECT VALUE COUNT(1) FROM c"
	queryParams := []azcosmos.QueryParameter{}
	conditions := []string{}
	paramIndex := 1

	if len(filter) > 0 {
		clause, filterParams, err := s.buildFilter(filter, &paramIndex)
		if err != nil {
			return "", nil, "", err
		}
		if clause != "" {
			conditions = append(conditions, clause)
			queryParams = append(queryParams, filterParams...)
		}
	}

	paramName := fmt.Sprintf("@param%d", paramIndex)
	conditions = append(conditions, fmt.Sprintf("%s = %s", pkRef, paramName))
	queryParams = append(queryParams, azcosmos.QueryParameter{
		Name:  paramName,
		Value: pk,
	})

	query += " WHERE " + strings.Join(conditions, " AND ")

	return query, queryParams, pk, nil
}

func (s *CosmosDBAdapter) Query(dest any, statement string, limit int, cursor string, params ...map[string]any) (string, error) {
	return s.QueryContext(context.Background(), dest, statement, limit, cursor, params...)
}

func (s *CosmosDBAdapter) QueryContext(ctx context.Context, dest any, statement string, limit int, cursor string, params ...map[string]any) (string, error) {
	// Note: For custom SQL queries, partition key parameters should be handled within the statement itself
	// The params are available but not automatically applied to the query
	// Users should include partition key conditions in their custom SQL statements when needed

	containerName := s.getContainerName(dest)
	containerClient, err := s.databaseClient.NewContainer(containerName)
	if err != nil {
		return "", fmt.Errorf("failed to create container client: %v", err)
	}

	// Set up query options
	enableCrossPartition := true
	queryOptions := &azcosmos.QueryOptions{
		EnableCrossPartitionQuery: &enableCrossPartition, // Enable cross-partition for custom queries
		PageSizeHint:              int32(limit),
	}

	// Handle cursor for pagination
	if cursor != "" {
		queryOptions.ContinuationToken = &cursor
	}

	// The statement always runs across partitions, so it gets the token for
	// every partition range rather than one partition's
	s.applySessionToken(containerName, "", queryOptions)

	// Execute the custom SQL statement
	// Cross-partition is enabled by default for custom queries
	pager := containerClient.NewQueryItemsPager(statement, azcosmos.NewPartitionKeyString(""), queryOptions)

	// Get first page
	page, err := pager.NextPage(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to execute query: %v", err)
	}

	// Process results
	var results []json.RawMessage
	for _, item := range page.Items {
		results = append(results, json.RawMessage(item))
	}

	// Unmarshal results
	if len(results) > 0 {
		resultsJSON, err := json.Marshal(results)
		if err != nil {
			return "", fmt.Errorf("failed to marshal results: %v", err)
		}
		err = json.Unmarshal(resultsJSON, dest)
		if err != nil {
			return "", fmt.Errorf("failed to unmarshal results: %v", err)
		}
	}

	// Return continuation token for next page
	nextCursor := ""
	if page.ContinuationToken != nil {
		nextCursor = *page.ContinuationToken
	}

	return nextCursor, nil
}

// executePaginatedQuery runs a cursor-paginated Cosmos DB query against the container for dest.
// The cursor is a Cosmos DB continuation token. ctx is propagated to the Cosmos SDK so callers
// can cancel or deadline the operation and so tracing instrumentation has a parent span to use.
func (s *CosmosDBAdapter) executePaginatedQuery(
	ctx context.Context,
	dest any,
	sortKey string,
	sortDirection SortingDirection,
	limit int,
	cursor string,
	where string,
	whereParams []azcosmos.QueryParameter,
	params ...map[string]any,
) (string, error) {
	if err := validateSortKey(sortKey); err != nil {
		return "", err
	}

	// Extract provider-specific parameters
	paramMap := extractParams(params...)

	containerName := s.getContainerName(dest)
	containerClient, err := s.databaseClient.NewContainer(containerName)
	if err != nil {
		return "", fmt.Errorf("failed to create container client: %v", err)
	}

	// Build base query
	query := "SELECT * FROM c"
	queryParams := append([]azcosmos.QueryParameter{}, whereParams...)

	// Build WHERE conditions
	conditions := []string{}
	if where != "" {
		conditions = append(conditions, where)
	}

	// Add partition key condition if provided in params
	pk, err := s.buildPartitionKey(paramMap)
	if err != nil {
		return "", fmt.Errorf("failed to build partition key: %v", err)
	}
	if pk != "" {
		pkRef, err := s.partitionKeyRef(paramMap)
		if err != nil {
			return "", err
		}
		paramName := fmt.Sprintf("@param%d", len(queryParams)+1)
		conditions = append(conditions, fmt.Sprintf("%s = %s", pkRef, paramName))
		queryParams = append(queryParams, azcosmos.QueryParameter{
			Name:  paramName,
			Value: pk,
		})
	}

	// Add WHERE clause if we have conditions
	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	// Add ordering - required for consistent pagination
	if sortKey != "" {
		sortRef, _ := cosmosFieldRef(sortKey) // validated by validateSortKey above
		query += fmt.Sprintf(" ORDER BY %s %s", sortRef, sortDirection)
	} else {
		// Use id as default sort key for consistent pagination
		query += fmt.Sprintf(" ORDER BY c.id %s", sortDirection)
	}

	// Set up query options
	queryOptions := &azcosmos.QueryOptions{
		QueryParameters: queryParams,
		PageSizeHint:    int32(limit),
	}

	// Handle cursor for pagination
	if cursor != "" {
		queryOptions.ContinuationToken = &cursor
	}
	s.applySessionToken(containerName, pk, queryOptions)

	// Execute query
	page, err := s.executeQuery(ctx, containerClient, query, paramMap, queryOptions)
	if err != nil {
		return "", fmt.Errorf("failed to execute query: %v", err)
	}

	// Process results
	results := []json.RawMessage{}
	for _, item := range page.Items {
		results = append(results, json.RawMessage(item))
	}

	// Unmarshal even an empty page, so a reused dest doesn't keep the rows of
	// an earlier page.
	resultsJSON, err := json.Marshal(results)
	if err != nil {
		return "", fmt.Errorf("failed to marshal results: %v", err)
	}
	if err := json.Unmarshal(resultsJSON, dest); err != nil {
		return "", fmt.Errorf("failed to unmarshal results: %v", err)
	}

	// Return continuation token for next page
	nextCursor := ""
	if page.ContinuationToken != nil {
		nextCursor = *page.ContinuationToken
	}

	return nextCursor, nil
}

func (s *CosmosDBAdapter) getContainerName(obj any) string {
	// Get the type of obj
	tableName := ""
	tableName = reflect.TypeOf(obj).String()
	tableName = tableName[strings.LastIndex(tableName, ".")+1:]

	// Convert the table name to snake case
	matchFirstCap := regexp.MustCompile("(.)([A-Z][a-z]+)")
	matchAllCap := regexp.MustCompile("([a-z0-9])([A-Z])")
	tableName = matchFirstCap.ReplaceAllString(tableName, "${1}_${2}")
	tableName = matchAllCap.ReplaceAllString(tableName, "${1}_${2}")

	tableName = strings.ToLower(tableName)
	tableName += "s"
	return tableName
}

func (s *CosmosDBAdapter) itemToMap(item any) map[string]interface{} {
	itemBytes, err := json.Marshal(item)
	if err != nil {
		return map[string]interface{}{}
	}
	var itemMap map[string]interface{}
	if err := json.Unmarshal(itemBytes, &itemMap); err != nil {
		return map[string]interface{}{}
	}
	return itemMap
}

// buildPartitionKey constructs a partition key from parameters
// Only supports explicit pk_field and pk_value parameters
func (s *CosmosDBAdapter) buildPartitionKey(paramMap map[string]any) (string, error) {
	// Check for pk_field and pk_value parameters
	if fieldName, exists := paramMap["pk_field"]; exists {
		if fieldStr, ok := fieldName.(string); ok && fieldStr != "" {
			if value, exists := paramMap["pk_value"]; exists {
				return fmt.Sprintf("%v", value), nil
			}
			return "", fmt.Errorf("pk_field specified but pk_value not found")
		}
		return "", fmt.Errorf("pk_field must be a non-empty string")
	}

	return "", nil // No partition key specified
}

// getPartitionKeyFieldName gets the partition key field name from params, defaulting to "pk"
func (s *CosmosDBAdapter) getPartitionKeyFieldName(paramMap map[string]any) string {
	if fieldName, exists := paramMap["pk_field"]; exists {
		if fieldStr, ok := fieldName.(string); ok && fieldStr != "" {
			return fieldStr
		}
	}
	return "pk" // Default
}

// executeQuery executes a query and handles single-partition vs cross-partition logic
func (s *CosmosDBAdapter) executeQuery(
	ctx context.Context,
	containerClient *azcosmos.ContainerClient,
	query string,
	paramMap map[string]any,
	queryOptions *azcosmos.QueryOptions,
) (azcosmos.QueryItemsResponse, error) {
	// Determine if we need cross-partition query
	pk, err := s.buildPartitionKey(paramMap)
	if err != nil {
		return azcosmos.QueryItemsResponse{}, fmt.Errorf("failed to build partition key: %v", err)
	}

	// Get first page
	var page azcosmos.QueryItemsResponse
	if pk != "" {
		// Single partition query - use the partition key
		pager := containerClient.NewQueryItemsPager(query, azcosmos.NewPartitionKeyString(pk), queryOptions)
		page, err = pager.NextPage(ctx)
	} else {
		// Cross-partition query
		enableCrossPartition := true
		queryOptions.EnableCrossPartitionQuery = &enableCrossPartition
		pager := containerClient.NewQueryItemsPager(query, azcosmos.NewPartitionKeyString(""), queryOptions)
		page, err = pager.NextPage(ctx)
	}

	return page, err
}

// validCosmosFieldPath matches a plain identifier or a dotted path of them
// (e.g. "address.city"), which Cosmos resolves as a nested property.
var validCosmosFieldPath = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)*$`)

// cosmosFieldRef renders a field path as a quoted property accessor
// (c["address"]["city"]). Quoting keeps names that are Cosmos keywords, such
// as value, order or top, valid; validating the path first keeps the quoting
// safe, since no part can contain a quote or bracket.
func cosmosFieldRef(path string) (string, bool) {
	if !validCosmosFieldPath.MatchString(path) {
		return "", false
	}
	return `c["` + strings.ReplaceAll(path, ".", `"]["`) + `"]`, true
}

// cosmosFilterRef is cosmosFieldRef for a filter key, with the error to return
// when the key is not a valid path.
func cosmosFilterRef(key string) (string, error) {
	ref, ok := cosmosFieldRef(key)
	if !ok {
		return "", fmt.Errorf("invalid filter key %q: must be an identifier or dotted path of identifiers", key)
	}
	return ref, nil
}

// partitionKeyRef returns the property accessor for pk_field. Unlike filter
// keys it must be a plain identifier: Create writes the partition value under
// that literal top-level key, so a dotted path would never match it.
func (s *CosmosDBAdapter) partitionKeyRef(paramMap map[string]any) (string, error) {
	name := s.getPartitionKeyFieldName(paramMap)
	if !validColumnName.MatchString(name) {
		return "", fmt.Errorf("invalid partition key field %q: must match [a-zA-Z_][a-zA-Z0-9_]*", name)
	}
	ref, _ := cosmosFieldRef(name)
	return ref, nil
}

// cosmosEquals builds an equality condition on ref. A nil value matches both
// an explicit null and a missing property, the same rows SQL's IS NULL finds;
// a plain "= null" would skip documents that never had the property.
func cosmosEquals(ref string, value any, paramIndex *int) (string, []azcosmos.QueryParameter) {
	if value == nil {
		return fmt.Sprintf("(NOT IS_DEFINED(%s) OR IS_NULL(%s))", ref, ref), nil
	}
	paramName := fmt.Sprintf("@param%d", *paramIndex)
	*paramIndex++
	return fmt.Sprintf("%s = %s", ref, paramName), []azcosmos.QueryParameter{{Name: paramName, Value: value}}
}

// buildFilter constructs WHERE clause conditions from filter map. Keys are
// written into the query text, so each must be a valid field path.
func (s *CosmosDBAdapter) buildFilter(filter map[string]any, paramIndex *int) (string, []azcosmos.QueryParameter, error) {
	conditions := []string{}
	queryParams := []azcosmos.QueryParameter{}

	for key, value := range filter {
		ref, err := cosmosFilterRef(key)
		if err != nil {
			return "", nil, err
		}
		if reflect.ValueOf(value).Kind() == reflect.Slice {
			// Handle IN clause for slices
			slice := reflect.ValueOf(value)
			if slice.Len() == 0 {
				// "IN ()" is a syntax error in Cosmos SQL; an empty set
				// matches nothing.
				conditions = append(conditions, "false")
				continue
			}
			placeholders := make([]string, slice.Len())
			for i := 0; i < slice.Len(); i++ {
				paramName := fmt.Sprintf("@param%d", *paramIndex)
				placeholders[i] = paramName
				queryParams = append(queryParams, azcosmos.QueryParameter{
					Name:  paramName,
					Value: slice.Index(i).Interface(),
				})
				*paramIndex++
			}
			conditions = append(conditions, fmt.Sprintf("%s IN (%s)", ref, strings.Join(placeholders, ", ")))
		} else {
			condition, params := cosmosEquals(ref, value, paramIndex)
			conditions = append(conditions, condition)
			queryParams = append(queryParams, params...)
		}
	}

	return strings.Join(conditions, " AND "), queryParams, nil
}

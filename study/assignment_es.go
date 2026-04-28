package study

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"strings"
	"time"

	"vindr-lab-api/entities"

	"github.com/elastic/go-elasticsearch/v7"
	"github.com/elastic/go-elasticsearch/v7/esapi"
	"go.uber.org/zap"
)

// AssignmentES is the Elasticsearch-backed store for study assignment
// workflow records.  See assignment.go for the document shape.
//
// During WL-2 the store operates in dual-write mode: callers write here in
// addition to Orthanc-metadata-key-1025.  All methods are best-effort with
// respect to the broader assignment flow — a failure here logs a warning
// but does not abort the request, because Orthanc remains source-of-truth
// until WL-4 cuts reads over.
type AssignmentES struct {
	esClient      *elasticsearch.Client
	indexAlias    string
	indexTemplate string
	logger        *zap.Logger
}

func NewAssignmentStore(es *elasticsearch.Client, indexAlias, indexTemplate string, logger *zap.Logger) *AssignmentES {
	return &AssignmentES{
		esClient:      es,
		indexAlias:    indexAlias,
		indexTemplate: indexTemplate,
		logger:        logger,
	}
}

// PutIndexTemplate registers the index template loaded from
// `templates/<indexTemplate>.json`.  Idempotent: if the template already
// exists Elasticsearch returns 400 and we treat it as success.
func (store *AssignmentES) PutIndexTemplate() error {
	file := strings.Join([]string{"templates", store.indexTemplate + ".json"}, "/")
	dat, err := ioutil.ReadFile(file)
	if err != nil {
		return fmt.Errorf("read template file %s: %w", file, err)
	}
	m := make(map[string]interface{})
	if err := json.Unmarshal(dat, &m); err != nil {
		return fmt.Errorf("parse template file %s: %w", file, err)
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(m); err != nil {
		return fmt.Errorf("encode template: %w", err)
	}

	// Note: Create=false so this is upsert-style.  An existing template is
	// treated as "already configured" — startup must be idempotent.
	create := false
	req := esapi.IndicesPutIndexTemplateRequest{
		Name:   store.indexTemplate,
		Body:   &buf,
		Create: &create,
	}
	ctx := context.Background()
	res, err := req.Do(ctx, store.esClient)
	if err != nil {
		return fmt.Errorf("put index template: %w", err)
	}
	defer res.Body.Close()
	if res.IsError() {
		return fmt.Errorf("put index template %s: status %s", store.indexTemplate, res.Status())
	}
	return nil
}

// EnsureIndex creates the assignment index if it does not exist.  Calling
// this at startup means the first Set() call doesn't have to race with
// auto-creation, and Search() against an empty index works.
func (store *AssignmentES) EnsureIndex() error {
	ctx := context.Background()

	existsReq := esapi.IndicesExistsRequest{Index: []string{store.indexAlias}}
	existsRes, err := existsReq.Do(ctx, store.esClient)
	if err != nil {
		return fmt.Errorf("check index exists: %w", err)
	}
	defer existsRes.Body.Close()
	if existsRes.StatusCode == 200 {
		return nil
	}

	createReq := esapi.IndicesCreateRequest{Index: store.indexAlias}
	createRes, err := createReq.Do(ctx, store.esClient)
	if err != nil {
		return fmt.Errorf("create index: %w", err)
	}
	defer createRes.Body.Close()
	if createRes.IsError() && createRes.StatusCode != 400 {
		// 400 = "resource_already_exists_exception" — benign race.
		return fmt.Errorf("create index %s: status %s", store.indexAlias, createRes.Status())
	}
	return nil
}

// Set upserts the assignment record keyed by normalized StudyInstanceUID.
// Caller must have already normalized the UID (strip any project prefix).
//
// Stamps Created on first write and Modified on every write.  Active is
// always set to true here — Unassign uses Deactivate() to soft-delete.
func (store *AssignmentES) Set(a Assignment) error {
	if a.StudyInstanceUID == "" {
		return fmt.Errorf("assignment.StudyInstanceUID is required")
	}
	if a.AssigneeID == "" {
		return fmt.Errorf("assignment.AssigneeID is required")
	}

	now := time.Now().UnixNano() / int64(time.Millisecond)
	a.Modified = now
	a.Active = true
	if a.Created == 0 {
		a.Created = now
	}
	if a.AssignedAt == "" {
		a.AssignedAt = time.Now().UTC().Format(time.RFC3339)
	}

	body, err := json.Marshal(a)
	if err != nil {
		return fmt.Errorf("marshal assignment: %w", err)
	}

	req := esapi.IndexRequest{
		Index:      store.indexAlias,
		DocumentID: a.StudyInstanceUID,
		Body:       bytes.NewReader(body),
		Refresh:    "true",
	}
	ctx := context.Background()
	res, err := req.Do(ctx, store.esClient.Transport)
	if err != nil {
		return fmt.Errorf("index assignment: %w", err)
	}
	defer res.Body.Close()
	if res.IsError() {
		return fmt.Errorf("index assignment %s: status %s", a.StudyInstanceUID, res.Status())
	}
	return nil
}

// Get returns the active assignment for a study, or (nil, nil) if no active
// assignment exists.  Only documents with active=true are returned.
func (store *AssignmentES) Get(studyInstanceUID string) (*Assignment, error) {
	if studyInstanceUID == "" {
		return nil, fmt.Errorf("studyInstanceUID is required")
	}

	req := esapi.GetRequest{
		Index:      store.indexAlias,
		DocumentID: studyInstanceUID,
	}
	ctx := context.Background()
	res, err := req.Do(ctx, store.esClient)
	if err != nil {
		return nil, fmt.Errorf("get assignment: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode == 404 {
		return nil, nil
	}
	if res.IsError() {
		return nil, fmt.Errorf("get assignment %s: status %s", studyInstanceUID, res.Status())
	}

	var envelope struct {
		Source Assignment `json:"_source"`
	}
	if err := json.NewDecoder(res.Body).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("decode assignment response: %w", err)
	}
	if !envelope.Source.Active {
		return nil, nil
	}
	return &envelope.Source, nil
}

// Deactivate marks the assignment for a study as inactive without deleting
// the document.  Preserves an audit trail of past assignments.  Returns
// nil (no error) if no document exists for that study.
func (store *AssignmentES) Deactivate(studyInstanceUID string) error {
	if studyInstanceUID == "" {
		return fmt.Errorf("studyInstanceUID is required")
	}

	doc := map[string]interface{}{
		"doc": map[string]interface{}{
			"active":   false,
			"modified": time.Now().UnixNano() / int64(time.Millisecond),
		},
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshal deactivate body: %w", err)
	}

	req := esapi.UpdateRequest{
		Index:      store.indexAlias,
		DocumentID: studyInstanceUID,
		Body:       bytes.NewReader(body),
		Refresh:    "true",
	}
	ctx := context.Background()
	res, err := req.Do(ctx, store.esClient)
	if err != nil {
		return fmt.Errorf("deactivate assignment: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode == 404 {
		// No prior assignment — nothing to deactivate, treat as success.
		return nil
	}
	if res.IsError() {
		return fmt.Errorf("deactivate assignment %s: status %s", studyInstanceUID, res.Status())
	}
	return nil
}

// TotalActiveCount returns the number of active assignment documents in
// the index.  Used by the WL-4 worklist endpoint to distinguish "ES has
// been backfilled and the user genuinely has no assignments" from
// "ES has never seen any data, fall back to the Orthanc-scan path".
//
// Cheap: a count query is metadata-only and returns in single-digit
// milliseconds even at millions of documents.
func (store *AssignmentES) TotalActiveCount() (int, error) {
	body := map[string]interface{}{
		"query": map[string]interface{}{
			"term": map[string]interface{}{"active": true},
		},
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return 0, fmt.Errorf("encode count query: %w", err)
	}

	req := esapi.CountRequest{
		Index: []string{store.indexAlias},
		Body:  &buf,
	}
	ctx := context.Background()
	res, err := req.Do(ctx, store.esClient)
	if err != nil {
		return 0, fmt.Errorf("count active assignments: %w", err)
	}
	defer res.Body.Close()
	if res.IsError() {
		return 0, fmt.Errorf("count active assignments: status %s", res.Status())
	}

	var envelope struct {
		Count int `json:"count"`
	}
	if err := json.NewDecoder(res.Body).Decode(&envelope); err != nil {
		return 0, fmt.Errorf("decode count response: %w", err)
	}
	return envelope.Count, nil
}

// QueryByAssignee returns active assignments owned by a given user, sorted
// by AssignedAt descending.  Used by the worklist endpoint after WL-4.
//
// Pagination: pass from/size, capped at 1000 per page by the caller.
func (store *AssignmentES) QueryByAssignee(assigneeID string, from, size int) ([]Assignment, *entities.ESReturn, error) {
	if assigneeID == "" {
		return nil, nil, fmt.Errorf("assigneeID is required")
	}
	if from < 0 {
		from = 0
	}
	if size <= 0 {
		size = 100
	}

	body := map[string]interface{}{
		"from": from,
		"size": size,
		"query": map[string]interface{}{
			"bool": map[string]interface{}{
				"filter": []map[string]interface{}{
					{"term": map[string]interface{}{"assignee_id": assigneeID}},
					{"term": map[string]interface{}{"active": true}},
				},
			},
		},
		"sort": []map[string]interface{}{
			{"assigned_at": map[string]interface{}{"order": "desc"}},
		},
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return nil, nil, fmt.Errorf("encode query: %w", err)
	}

	es := store.esClient
	res, err := es.Search(
		es.Search.WithContext(context.Background()),
		es.Search.WithIndex(store.indexAlias),
		es.Search.WithBody(&buf),
		es.Search.WithTrackTotalHits(true),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("search assignments: %w", err)
	}
	defer res.Body.Close()

	if res.IsError() {
		return nil, nil, fmt.Errorf("search assignments: status %s", res.Status())
	}

	var esReturn entities.ESReturn
	if err := json.NewDecoder(res.Body).Decode(&esReturn); err != nil {
		return nil, nil, fmt.Errorf("decode search response: %w", err)
	}

	out := make([]Assignment, 0, len(esReturn.Hits.Hits))
	for _, hit := range esReturn.Hits.Hits {
		var a Assignment
		raw, _ := json.Marshal(hit.Source)
		if err := json.Unmarshal(raw, &a); err == nil {
			out = append(out, a)
		}
	}
	return out, &esReturn, nil
}

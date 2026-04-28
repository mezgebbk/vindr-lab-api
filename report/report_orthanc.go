package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"net/http"
	"time"

	"github.com/gojektech/heimdall/v6/httpclient"
	"github.com/google/uuid"
)

type ReportOrthanC struct {
	uri        string
	httpClient *httpclient.Client
}

// reportBasicAuthTransport wraps an http.RoundTripper and injects HTTP Basic Auth on every request.
type reportBasicAuthTransport struct {
	username string
	password string
	wrapped  http.RoundTripper
}

func (t *reportBasicAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.SetBasicAuth(t.username, t.password)
	return t.wrapped.RoundTrip(cloned)
}

func NewReportOrthanC(uri, username, password string) *ReportOrthanC {
	timeout := 10000 * time.Millisecond

	// Clone the default transport so we do NOT mutate the global http.DefaultTransport.
	// Mutating the global would apply InsecureSkipVerify to every http.Client in the
	// entire process — a security hazard and hard to reason about.
	defaultTr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		defaultTr = &http.Transport{}
	}
	tr := defaultTr.Clone()

	var transport http.RoundTripper = tr
	if username != "" {
		transport = &reportBasicAuthTransport{username: username, password: password, wrapped: tr}
	}
	client := &http.Client{Transport: transport}

	httpClient := httpclient.NewClient(
		httpclient.WithHTTPClient(client),
		httpclient.WithHTTPTimeout(timeout),
		httpclient.WithRetryCount(3),
	)

	return &ReportOrthanC{
		uri:        uri,
		httpClient: httpClient,
	}
}

// FindStudyByUID finds an Orthanc study ID by StudyInstanceUID
func (orthanc *ReportOrthanC) FindStudyByUID(studyUID string) (string, error) {
	var buf bytes.Buffer

	body := map[string]interface{}{
		"Level": "Study",
		"Limit": 100,
		"Query": map[string]string{
			"StudyInstanceUID": studyUID,
		},
	}

	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return "", fmt.Errorf("error encoding query: %s", err)
	}

	req, err := http.NewRequest("POST", fmt.Sprintf("%s/tools/find", orthanc.uri), &buf)
	if err != nil {
		return "", err
	}

	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return "", errors.New(res.Status)
	}

	studies := make([]string, 0)
	if err := json.NewDecoder(res.Body).Decode(&studies); err != nil {
		return "", fmt.Errorf("error parsing response: %s", err)
	}

	if len(studies) > 0 {
		return studies[0], nil
	}

	return "", errors.New("study not found")
}

// FindReportSRByStudyUID returns the Orthanc study ID (report stored as metadata)
func (orthanc *ReportOrthanC) FindReportSRByStudyUID(studyUID string) ([]string, error) {
	// Find the study
	studyID, err := orthanc.FindStudyByUID(studyUID)
	if err != nil {
		return []string{}, nil // No study = no reports
	}

	// Check if metadata exists
	req, err := http.NewRequest("GET", fmt.Sprintf("%s/studies/%s/metadata/1024", orthanc.uri, studyID), nil)
	if err != nil {
		return []string{}, nil
	}

	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return []string{}, nil
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return []string{}, nil // No report exists
	}

	if res.StatusCode == http.StatusOK {
		return []string{studyID}, nil // Report exists
	}

	return []string{}, nil
}

// readMetadata fetches raw metadata 1024 from an Orthanc study.
// Returns nil, nil when no metadata exists yet.
func (orthanc *ReportOrthanC) readMetadata(studyID string) (map[string]interface{}, error) {
	req, err := http.NewRequest("GET", fmt.Sprintf("%s/studies/%s/metadata/1024", orthanc.uri, studyID), nil)
	if err != nil {
		return nil, err
	}
	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}
	var meta map[string]interface{}
	if err := json.NewDecoder(res.Body).Decode(&meta); err != nil {
		return nil, fmt.Errorf("error parsing metadata: %s", err)
	}
	return meta, nil
}

// writeMetadata stores data as metadata 1024 on an Orthanc study.
func (orthanc *ReportOrthanC) writeMetadata(studyID string, data map[string]interface{}) error {
	metaBytes, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("error encoding metadata: %s", err)
	}
	req, err := http.NewRequest("PUT",
		fmt.Sprintf("%s/studies/%s/metadata/1024", orthanc.uri, studyID),
		bytes.NewReader(metaBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		bodyBytes, _ := ioutil.ReadAll(res.Body)
		return fmt.Errorf("error storing metadata: %s - %s", res.Status, string(bodyBytes))
	}
	return nil
}

// toV2 converts a raw metadata map (V1 flat or V2 per-user) into ReportMetaV2.
// V1 blobs are migrated under their user_id key (or "legacy" if missing).
func toV2(raw map[string]interface{}) *ReportMetaV2 {
	v2 := &ReportMetaV2{Users: make(map[string]*UserReportEntry)}
	if raw == nil {
		return v2
	}
	if usersIface, ok := raw["users"]; ok {
		if usersMap, ok := usersIface.(map[string]interface{}); ok {
			for uid, entryIface := range usersMap {
				if entryMap, ok := entryIface.(map[string]interface{}); ok {
					entry := &UserReportEntry{}
					if c, ok := entryMap["content"].(string); ok {
						entry.Content = c
					}
					if s, ok := entryMap["status"].(string); ok {
						entry.Status = s
					}
					if t, ok := entryMap["timestamp"].(string); ok {
						entry.Timestamp = t
					}
					if r, ok := entryMap["report_id"].(string); ok {
						entry.ReportID = r
					}
					v2.Users[uid] = entry
				}
			}
			return v2
		}
	}
	// V1 flat format: migrate single entry under its user_id (or "legacy")
	uid := "legacy"
	if v, ok := raw["user_id"].(string); ok && v != "" {
		uid = v
	}
	entry := &UserReportEntry{}
	if c, ok := raw["content"].(string); ok {
		entry.Content = c
	}
	if s, ok := raw["status"].(string); ok {
		entry.Status = s
	}
	if t, ok := raw["timestamp"].(string); ok {
		entry.Timestamp = t
	}
	if r, ok := raw["report_id"].(string); ok {
		entry.ReportID = r
	}
	if entry.ReportID == "" {
		entry.ReportID = uuid.New().String()
	}
	v2.Users[uid] = entry
	return v2
}

// CreateDICOMSR stores a per-user report entry as metadata on the Orthanc study.
// Existing entries for other users are preserved.
func (orthanc *ReportOrthanC) CreateDICOMSR(studyUID, content, status, userID string) (string, error) {
	studyID, err := orthanc.FindStudyByUID(studyUID)
	if err != nil {
		return "", fmt.Errorf("error finding study: %s", err)
	}

	raw, err := orthanc.readMetadata(studyID)
	if err != nil {
		raw = nil // Start fresh if unreadable
	}

	v2 := toV2(raw)
	entry := v2.Users[userID]
	if entry == nil {
		entry = &UserReportEntry{ReportID: uuid.New().String()}
		v2.Users[userID] = entry
	}
	entry.Content = content
	entry.Status = status
	entry.Timestamp = time.Now().Format(time.RFC3339)

	// Marshal back to generic map for writeMetadata
	v2Bytes, err := json.Marshal(v2)
	if err != nil {
		return "", fmt.Errorf("error encoding report: %s", err)
	}
	var v2Map map[string]interface{}
	if err := json.Unmarshal(v2Bytes, &v2Map); err != nil {
		return "", fmt.Errorf("error converting report: %s", err)
	}

	if err := orthanc.writeMetadata(studyID, v2Map); err != nil {
		return "", err
	}
	return studyID, nil
}

// GetSRContent retrieves a specific user's report entry from Orthanc study metadata.
// Returns content, status, timestamp, userID, error.
// Returns ("", "none", "", userID, nil) when the user has no report entry yet.
func (orthanc *ReportOrthanC) GetSRContent(orthancStudyID, userID string) (string, string, string, string, error) {
	raw, err := orthanc.readMetadata(orthancStudyID)
	if err != nil {
		return "", "", "", userID, err
	}
	if raw == nil {
		return "", "none", "", userID, nil
	}
	v2 := toV2(raw)
	entry, ok := v2.Users[userID]
	if !ok || entry == nil {
		return "", "none", "", userID, nil
	}
	return entry.Content, entry.Status, entry.Timestamp, userID, nil
}

// GetAllUserReports returns all per-user report entries for a study.
func (orthanc *ReportOrthanC) GetAllUserReports(orthancStudyID string) ([]*ReportHistoryEntry, error) {
	raw, err := orthanc.readMetadata(orthancStudyID)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return []*ReportHistoryEntry{}, nil
	}
	v2 := toV2(raw)
	results := make([]*ReportHistoryEntry, 0, len(v2.Users))
	for uid, entry := range v2.Users {
		results = append(results, &ReportHistoryEntry{
			UserID:    uid,
			Content:   entry.Content,
			Status:    entry.Status,
			Timestamp: entry.Timestamp,
			ReportID:  entry.ReportID,
		})
	}
	return results, nil
}

// DeleteSRInstance removes metadata from an Orthanc study  
func (orthanc *ReportOrthanC) DeleteSRInstance(orthancStudyID string) error {
	req, err := http.NewRequest("DELETE", fmt.Sprintf("%s/studies/%s/metadata/1024", orthanc.uri, orthancStudyID), nil)
	if err != nil {
		return err
	}

	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNotFound {
		return errors.New(res.Status)
	}

	return nil
}
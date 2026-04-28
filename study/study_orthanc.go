package study

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"os"
	"strings"
	"time"

	"vindr-lab-api/entities"
	"vindr-lab-api/utils"

	"github.com/gojektech/heimdall/v6/httpclient"
)

type StudyOrthanC struct {
	uri        string
	httpClient *httpclient.Client
}

const studyAssignmentMetadataKey = 1025

// StudyAssignmentData holds all assignment metadata stored for a study.
type StudyAssignmentData struct {
	AssigneeID       string `json:"assignee_id"`
	StudyInstanceUID string `json:"study_instance_uid"`
	AssignedAt       string `json:"assigned_at"`
	Priority         string `json:"priority"`
	Notes            string `json:"notes,omitempty"`
}

// basicAuthTransport wraps an http.RoundTripper and injects HTTP Basic Auth on every request.
type basicAuthTransport struct {
	username string
	password string
	wrapped  http.RoundTripper
}

func (t *basicAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.SetBasicAuth(t.username, t.password)
	return t.wrapped.RoundTrip(cloned)
}

func NewStudyOrthanC(uri, username, password string) *StudyOrthanC {
	timeout := 5000 * time.Millisecond

	// Clone the default transport so we do NOT mutate the global http.DefaultTransport.
	// Mutating the global transport would apply InsecureSkipVerify to every http.Client
	// in the entire process (including other packages), which is both a security hazard
	// and hard to reason about.  The clone is owned exclusively by this StudyOrthanC.
	defaultTr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		defaultTr = &http.Transport{}
	}
	tr := defaultTr.Clone()
	tr.TLSClientConfig.InsecureSkipVerify = true

	var transport http.RoundTripper = tr
	if username != "" {
		transport = &basicAuthTransport{username: username, password: password, wrapped: tr}
	}
	client := &http.Client{Transport: transport}

	httpClient := httpclient.NewClient(
		httpclient.WithHTTPClient(client),
		httpclient.WithHTTPTimeout(timeout),
		httpclient.WithRetryCount(3),
	)

	return &StudyOrthanC{
		uri:        uri,
		httpClient: httpClient,
	}
}

func (orthanc *StudyOrthanC) FindObjectByUID(scope, uid string) (string, error) {
	var buf bytes.Buffer

	level := ""
	switch scope {
	case "Study":
		level = "Study"
		break
	case "Series":
		level = "Series"
		break
	case "SOP":
		level = "Instance"
		break
	}

	body := &kvStr2Inf{
		"Level": level,
		"Limit": 100,
		"Query": kvStr2Inf{
			fmt.Sprintf("%sInstanceUID", scope): uid,
		},
	}
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return "", fmt.Errorf("Error encoding query: %s", err)
	}
	req, err := http.NewRequest("POST", fmt.Sprintf("%s/tools/find", orthanc.uri), &buf)
	if err != nil {
		return "", err
	}
	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return "", err
	}

	if res.StatusCode != http.StatusOK {
		return "", errors.New(res.Status)
	}

	studies := make([]string, 0)
	defer res.Body.Close()
	if err := json.NewDecoder(res.Body).Decode(&studies); err != nil {
		return "", fmt.Errorf("Error parsing the response body: %s", err)
	}

	if len(studies) > 0 {
		return studies[0], nil
	}

	return "", errors.New("[MANUAL] Data is empty")
}

func (orthanc *StudyOrthanC) FindStudyByAssignmentUID(studyUID string) (string, string, error) {
	if studyUID == "" {
		return "", "", errors.New("study UID is empty")
	}

	normalizedUID := normalizeStudyInstanceUID(studyUID)
	lookupUIDs := []string{studyUID}
	if normalizedUID != studyUID {
		lookupUIDs = append(lookupUIDs, normalizedUID)
	}

	for _, lookupUID := range lookupUIDs {
		orthancStudyID, err := orthanc.FindObjectByUID("Study", lookupUID)
		if err == nil && orthancStudyID != "" {
			return orthancStudyID, lookupUID, nil
		}
	}

	allStudies, err := orthanc.GetAllStudies()
	if err != nil {
		return "", "", err
	}

	for _, study := range allStudies {
		studyID, ok := study["ID"].(string)
		if !ok || studyID == "" {
			continue
		}

		mainTags, ok := study["MainDicomTags"].(map[string]interface{})
		if !ok {
			continue
		}

		orthancStudyUID, ok := mainTags["StudyInstanceUID"].(string)
		if !ok || orthancStudyUID == "" {
			continue
		}

		if orthancStudyUID == studyUID || orthancStudyUID == normalizedUID || normalizeStudyInstanceUID(orthancStudyUID) == normalizedUID {
			return studyID, orthancStudyUID, nil
		}
	}

	return "", "", fmt.Errorf("study not found for UID %s", studyUID)
}

func (orthanc *StudyOrthanC) DeleteDicomFile(studyOrthanC *StudyOrthanC, s Study) error {
	// StudyInstanceUID stored in ES is already prefixed as "{project_id}.{original_uid}" by the uploader
	orthancStudyID, err := studyOrthanC.FindObjectByUID("Study", s.DICOMTags.StudyInstanceUID[0])
	if err != nil {
		utils.LogError(err)
		return err
	}

	err = orthanc.DeleteStudy(orthancStudyID)
	if err != nil {
		utils.LogError(err)
		return err
	}

	return nil
}

func (orthanc *StudyOrthanC) DeleteStudy(orthancStudyID string) error {
	req, err := http.NewRequest("DELETE", fmt.Sprintf("%s/studies/%s", orthanc.uri, orthancStudyID), nil)
	if err != nil {
		return err
	}
	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return err
	}

	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status)
	}

	return nil
}

// derivedModalities are the DICOM modality codes that should NOT be
// treated as the "primary" imaging modality for a study — they are
// derived/secondary capture (structured reports, segmentations, etc.).
// Used by GetStudyDetails to pick the right Series when a study contains
// both primary images and derived artefacts.
var derivedModalities = map[string]bool{
	"SR": true, "SEG": true, "PR": true, "KO": true,
	"RTSTRUCT": true, "RTDOSE": true, "RTPLAN": true, "RTRECORD": true, "REG": true,
}

// GetStudyDetails fetches a single study + its best-modality series in
// the same shape the worklist endpoint expects.  Extracted from
// GetAllStudies so both the slow scan path and the WL-4 fast path can
// share the same enrichment logic without duplicating it.
//
// Returns nil with a wrapped error if the study cannot be fetched.  The
// caller is expected to skip and continue, not abort the whole request.
func (orthanc *StudyOrthanC) GetStudyDetails(orthancStudyID string) (map[string]interface{}, error) {
	if orthancStudyID == "" {
		return nil, errors.New("orthancStudyID is empty")
	}

	studyReq, err := http.NewRequest("GET", fmt.Sprintf("%s/studies/%s", orthanc.uri, orthancStudyID), nil)
	if err != nil {
		return nil, fmt.Errorf("build study request: %w", err)
	}
	studyRes, err := orthanc.httpClient.Do(studyReq)
	if err != nil {
		return nil, fmt.Errorf("fetch study %s: %w", orthancStudyID, err)
	}
	defer studyRes.Body.Close()
	if studyRes.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch study %s: status %s", orthancStudyID, studyRes.Status)
	}

	var study map[string]interface{}
	if err := json.NewDecoder(studyRes.Body).Decode(&study); err != nil {
		return nil, fmt.Errorf("decode study %s: %w", orthancStudyID, err)
	}

	// Pick the best (non-derived) series so the dashboard can show the
	// correct modality icon.  After SR generation Orthanc may list the SR
	// series first, which would otherwise show a "structured report"
	// badge on a CT or X-ray study.
	if series, ok := study["Series"].([]interface{}); ok && len(series) > 0 {
		var bestSeriesData map[string]interface{}
		for _, s := range series {
			seriesID, ok := s.(string)
			if !ok {
				continue
			}
			seriesReq, err := http.NewRequest("GET", fmt.Sprintf("%s/series/%s", orthanc.uri, seriesID), nil)
			if err != nil {
				continue
			}
			seriesRes, err := orthanc.httpClient.Do(seriesReq)
			if err != nil || seriesRes.StatusCode != http.StatusOK {
				if seriesRes != nil {
					seriesRes.Body.Close()
				}
				continue
			}
			var seriesData map[string]interface{}
			if err := json.NewDecoder(seriesRes.Body).Decode(&seriesData); err != nil {
				seriesRes.Body.Close()
				continue
			}
			seriesRes.Body.Close()
			if bestSeriesData == nil {
				bestSeriesData = seriesData
			}
			if mainDicomTags, ok := seriesData["MainDicomTags"].(map[string]interface{}); ok {
				if modStr, ok := mainDicomTags["Modality"].(string); ok {
					if !derivedModalities[strings.ToUpper(modStr)] {
						bestSeriesData = seriesData
						break
					}
				}
			}
		}
		if bestSeriesData != nil {
			study["SeriesData"] = bestSeriesData
		}
	}

	return study, nil
}

// ResolveOrthancStudyID returns the Orthanc internal study ID for a
// DICOM StudyInstanceUID without falling back to a full GetAllStudies
// scan on miss.  Used by the WL-4 worklist fast path: if the UID is not
// found via direct lookup, return an error so the caller can skip the
// study rather than triggering an O(N) scan that would defeat the
// whole purpose of the refactor.
func (orthanc *StudyOrthanC) ResolveOrthancStudyID(studyUID string) (string, error) {
	if studyUID == "" {
		return "", errors.New("studyUID is empty")
	}
	normalized := normalizeStudyInstanceUID(studyUID)
	if id, err := orthanc.FindObjectByUID("Study", normalized); err == nil && id != "" {
		return id, nil
	}
	if normalized != studyUID {
		if id, err := orthanc.FindObjectByUID("Study", studyUID); err == nil && id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("study not found for UID %s", studyUID)
}

// CountPriorStudies counts studies for the given patient with a
// StudyDate strictly earlier than beforeDate (excluding excludeOrthancID
// so the current study itself is not counted).  Uses Orthanc's
// /tools/find which is index-backed (PostgreSQL-indexed since Phase 1)
// and returns in single-digit milliseconds even at hundreds of
// thousands of studies — this is the right scaling tool, unlike the
// previous GetAllStudies in-memory scan.
//
// beforeDate is expected in DICOM format (YYYYMMDD).  Empty patientID
// or beforeDate yield 0 with no error.
func (orthanc *StudyOrthanC) CountPriorStudies(patientID, beforeDate, excludeOrthancID string) (int, error) {
	if patientID == "" || beforeDate == "" {
		return 0, nil
	}

	body := map[string]interface{}{
		"Level": "Study",
		"Query": map[string]interface{}{
			"PatientID": patientID,
			// DICOM date range "-YYYYMMDD" means "everything before
			// or equal to YYYYMMDD".  We post-filter < beforeDate
			// in Go below to enforce strict less-than.
			"StudyDate": fmt.Sprintf("-%s", beforeDate),
		},
		"Limit":  500,
		"Expand": true,
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(body); err != nil {
		return 0, fmt.Errorf("encode priors query: %w", err)
	}

	req, err := http.NewRequest("POST", fmt.Sprintf("%s/tools/find", orthanc.uri), &buf)
	if err != nil {
		return 0, fmt.Errorf("build priors request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("fetch priors: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("priors query: status %s", res.Status)
	}

	var matches []map[string]interface{}
	if err := json.NewDecoder(res.Body).Decode(&matches); err != nil {
		return 0, fmt.Errorf("decode priors response: %w", err)
	}

	count := 0
	for _, m := range matches {
		id, _ := m["ID"].(string)
		if id == excludeOrthancID {
			continue
		}
		mainTags, _ := m["MainDicomTags"].(map[string]interface{})
		if mainTags == nil {
			continue
		}
		date, _ := mainTags["StudyDate"].(string)
		if date == "" || date >= beforeDate {
			continue
		}
		count++
	}
	return count, nil
}

func (orthanc *StudyOrthanC) GetAllStudies() ([]map[string]interface{}, error) {
	// Get list of all study IDs
	req, err := http.NewRequest("GET", fmt.Sprintf("%s/studies", orthanc.uri), nil)
	if err != nil {
		return nil, err
	}

	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}

	var studyIDs []string
	if err := json.NewDecoder(res.Body).Decode(&studyIDs); err != nil {
		return nil, err
	}

	// Fetch detailed info for each study using the shared GetStudyDetails
	// helper so the slow scan path and the WL-4 fast path produce the
	// same per-study shape (including SeriesData modality enrichment).
	studies := make([]map[string]interface{}, 0, len(studyIDs))
	for _, studyID := range studyIDs {
		study, err := orthanc.GetStudyDetails(studyID)
		if err != nil {
			utils.LogError(err)
			continue
		}
		studies = append(studies, study)
	}

	return studies, nil
}

func (orthanc *StudyOrthanC) GetInstancesByStudy(orthancStudyID string) (*[]entities.OrthancInstance, error) {
	uri := fmt.Sprintf("%s/studies/%s/instances", orthanc.uri, orthancStudyID)
	req, err := http.NewRequest("GET", uri, nil)
	if err != nil {
		return nil, err
	}
	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	tags := make([]entities.OrthancInstance, 0)
	if err := json.NewDecoder(res.Body).Decode(&tags); err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}

	return &tags, nil
}

func (orthanc *StudyOrthanC) GetInstancesBySeries(orthancStudyID string) (*[]entities.OrthancInstance, error) {
	uri := fmt.Sprintf("%s/series/%s/instances", orthanc.uri, orthancStudyID)
	req, err := http.NewRequest("GET", uri, nil)
	if err != nil {
		return nil, err
	}
	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	tags := make([]entities.OrthancInstance, 0)
	if err := json.NewDecoder(res.Body).Decode(&tags); err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}

	return &tags, nil
}

func (orthanc *StudyOrthanC) GetSimplifiedTagsByID(orthancImageID string) (*entities.OrthancSimplfiedTags, error) {
	uri := fmt.Sprintf("%s/instances/%s/simplified-tags", orthanc.uri, orthancImageID)

	req, err := http.NewRequest("GET", uri, nil)
	if err != nil {
		return nil, err
	}
	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return nil, err
	}

	tags := entities.OrthancSimplfiedTags{}
	if err := json.NewDecoder(res.Body).Decode(&tags); err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}

	return &tags, nil
}

func (orthanc *StudyOrthanC) SetStudyAssignment(studyUID, assigneeID, priority, notes string) error {
	orthancStudyID, resolvedStudyUID, err := orthanc.FindStudyByAssignmentUID(studyUID)
	if err != nil {
		return err
	}

	payload := map[string]interface{}{
		"assignee_id":        assigneeID,
		"study_instance_uid": normalizeStudyInstanceUID(resolvedStudyUID),
		"assigned_at":        time.Now().Format(time.RFC3339),
		"priority":           priority,
		"notes":              notes,
	}

	metaBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("error encoding assignment metadata: %s", err)
	}

	req, err := http.NewRequest(
		"PUT",
		fmt.Sprintf("%s/studies/%s/metadata/%d", orthanc.uri, orthancStudyID, studyAssignmentMetadataKey),
		bytes.NewReader(metaBytes),
	)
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
		return fmt.Errorf("error storing assignment metadata: %s - %s", res.Status, string(bodyBytes))
	}

	return nil
}

func (orthanc *StudyOrthanC) GetStudyAssignment(studyUID string) (*StudyAssignmentData, error) {
	orthancStudyID, _, err := orthanc.FindStudyByAssignmentUID(studyUID)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(
		"GET",
		fmt.Sprintf("%s/studies/%s/metadata/%d", orthanc.uri, orthancStudyID, studyAssignmentMetadataKey),
		nil,
	)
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

	var payload map[string]interface{}
	if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("error parsing assignment metadata: %s", err)
	}

	assigneeID, _ := payload["assignee_id"].(string)
	if assigneeID == "" {
		return nil, nil
	}

	data := &StudyAssignmentData{AssigneeID: assigneeID}
	if v, ok := payload["study_instance_uid"].(string); ok {
		data.StudyInstanceUID = v
	}
	if v, ok := payload["assigned_at"].(string); ok {
		data.AssignedAt = v
	}
	if v, ok := payload["priority"].(string); ok {
		data.Priority = v
	}
	if v, ok := payload["notes"].(string); ok {
		data.Notes = v
	}
	return data, nil
}

func (orthanc *StudyOrthanC) DeleteStudyAssignment(studyUID string) error {
	orthancStudyID, _, err := orthanc.FindStudyByAssignmentUID(studyUID)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(
		"DELETE",
		fmt.Sprintf("%s/studies/%s/metadata/%d", orthanc.uri, orthancStudyID, studyAssignmentMetadataKey),
		nil,
	)
	if err != nil {
		return err
	}

	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	// 404 means metadata doesn't exist, which is okay
	if res.StatusCode == http.StatusNotFound {
		return nil
	}

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("error deleting assignment metadata: %s", res.Status)
	}

	return nil
}

// DownloadStudy from OrthanC
// format: dicom, zip
func (orthanc *StudyOrthanC) DownloadStudy(orthancStudyID, format, filepath string) error {
	dlType := "archive"
	if format == "zip" {
		dlType = "media"
	}

	req, err := http.NewRequest("GET", fmt.Sprintf("%s/studies/%s/%s", orthanc.uri, orthancStudyID, dlType), nil)
	if err != nil {
		return err
	}
	res, err := orthanc.httpClient.Do(req)
	if err != nil {
		return err
	}

	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status)
	}

	// Create the file
	out, err := os.Create(filepath)
	if err != nil {
		return err
	}
	defer out.Close()

	// Write the body to file
	_, err = io.Copy(out, res.Body)

	return err
}

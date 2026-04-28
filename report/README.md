# Report Module - DICOM SR Backend

## Overview
This module implements a backend system for storing and retrieving radiologist reports as **DICOM Structured Reports (SR)** in the Orthanc PACS server. Reports are persisted as DICOM instances, ensuring interoperability and compliance with medical imaging standards.

## Architecture

### Components
1. **report.go** - Data models and structs
2. **report_orthanc.go** - Orthanc PACS integration client
3. **report_api.go** - REST API HTTP handlers

### Storage Strategy
- Reports are stored as **DICOM SR instances** (SOP Class UID: `1.2.840.10008.5.1.4.1.1.88.11` - Basic Text SR)
- Each report is linked to a study via `StudyInstanceUID`
- Reports persist in Orthanc PACS (survive page refresh and system restarts)
- Two status states: `draft` (editable) and `submitted` (final)

## Data Models

### Report
```go
type Report struct {
    ID               string     // Unique report identifier
    StudyInstanceUID string     // DICOM StudyInstanceUID
    Status           string     // "draft" or "submitted"
    Content          string     // Report text content
    CreatedAt        time.Time  // Creation timestamp
    UpdatedAt        time.Time  // Last update timestamp
    SubmittedAt      *time.Time // Submission timestamp (nil if draft)
    UserID           string     // User who created the report
    OrthancID        string     // Orthanc instance ID for SR
}
```

### Request Types
```go
// For saving drafts
type ReportDraftRequest struct {
    StudyInstanceUID string `json:"studyInstanceUID" binding:"required"`
    Content          string `json:"content" binding:"required"`
}

// For submitting final reports
type ReportSubmitRequest struct {
    StudyInstanceUID string `json:"studyInstanceUID" binding:"required"`
    Content          string `json:"content" binding:"required"`
}
```

## API Endpoints

Base path: `/api/reports`

### 1. Get Report
```
GET /api/reports/:studyUID
```

**Description:** Retrieves the current report for a study.

**Response:**
- **200 OK** - Report found
  ```json
  {
    "id": "uuid",
    "studyInstanceUID": "1.2.840...",
    "status": "draft",
    "content": "Report text...",
    "orthancID": "orthanc-instance-id",
    "createdAt": "2024-01-01T10:00:00Z",
    "updatedAt": "2024-01-01T10:30:00Z",
    "submittedAt": null
  }
  ```
- **200 OK** - No report exists
  ```json
  {
    "status": "none",
    "content": "",
    "studyInstanceUID": "1.2.840..."
  }
  ```

### 2. Save Draft
```
POST /api/reports/draft
```

**Description:** Saves or updates a draft report. Replaces any existing draft for the study.

**Request Body:**
```json
{
  "studyInstanceUID": "1.2.840...",
  "content": "Draft report text..."
}
```

**Response:**
- **200 OK** - Draft saved successfully
  ```json
  {
    "id": "uuid",
    "studyInstanceUID": "1.2.840...",
    "status": "draft",
    "content": "Draft report text...",
    "orthancID": "orthanc-instance-id",
    "createdAt": "2024-01-01T10:00:00Z",
    "updatedAt": "2024-01-01T10:00:00Z"
  }
  ```

### 3. Submit Report
```
POST /api/reports/submit
```

**Description:** Submits a final report. Deletes any existing drafts and creates a submitted SR.

**Request Body:**
```json
{
  "studyInstanceUID": "1.2.840...",
  "content": "Final report text..."
}
```

**Response:**
- **200 OK** - Report submitted successfully
  ```json
  {
    "id": "uuid",
    "studyInstanceUID": "1.2.840...",
    "status": "submitted",
    "content": "Final report text...",
    "orthancID": "orthanc-instance-id",
    "submittedAt": "2024-01-01T11:00:00Z",
    "createdAt": "2024-01-01T11:00:00Z",
    "updatedAt": "2024-01-01T11:00:00Z"
  }
  ```

## DICOM SR Structure

Reports are stored as DICOM Structured Reports with the following key tags:

```
- SOPClassUID: 1.2.840.10008.5.1.4.1.1.88.11 (Basic Text SR)
- StudyInstanceUID: Linked to parent study
- SeriesInstanceUID: Unique for each report
- Modality: SR
- SeriesNumber: 9999 (high number to separate from imaging series)
- SeriesDescription: "Report - draft" or "Report - submitted"
- TextValue: Report content
- ContentDescription: "Status: {status}, User: {userID}"
```

## Workflow

### Draft Workflow
1. User writes report in UI
2. User clicks "Save" button
3. Frontend calls `POST /api/reports/draft`
4. Backend creates DICOM SR with status="draft"
5. SR is uploaded to Orthanc
6. Old drafts are deleted (only one draft per study)

### Submit Workflow
1. User finalizes report
2. User clicks "Submit" button
3. Confirmation modal appears
4. User confirms submission
5. Frontend calls `POST /api/reports/submit`
6. Backend creates DICOM SR with status="submitted"
7. Draft is deleted (if exists)
8. Report becomes read-only

### Retrieve Workflow
1. User opens study in viewer
2. Frontend calls `GET /api/reports/:studyUID`
3. Backend queries Orthanc for SR instances
4. If found, returns latest report with content and status
5. If not found, returns status="none"
6. UI updates status indicator and shows/hides report content

## Integration Points

### Orthanc PACS
- **Base URL:** `orthanc.uri` from config (e.g., `http://orthanc:8042`)
- **Authentication:** None (internal network)
- **Operations:**
  - `POST /tools/find` - Query for SR instances by StudyInstanceUID
  - `POST /tools/create-dicom` - Create new DICOM SR instance
  - `GET /instances/:id/simplified-tags` - Retrieve SR content
  - `DELETE /instances/:id` - Delete draft SRs

### Frontend Components
- **ReportPanel.js** - Main report UI with editor
- **ReportEditor.js** - Text editor component
- **VinLabToolbarRow.js** - Status indicator badge
- **ReportTab.js** - Vertical sidebar button

### API Service (Frontend)
Create `reportService.js`:
```javascript
export const getReport = async (studyUID) => {
  const response = await fetch(`/api/reports/${studyUID}`);
  return response.json();
};

export const saveDraft = async (studyUID, content) => {
  const response = await fetch('/api/reports/draft', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ studyInstanceUID: studyUID, content }),
  });
  return response.json();
};

export const submitReport = async (studyUID, content) => {
  const response = await fetch('/api/reports/submit', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ studyInstanceUID: studyUID, content }),
  });
  return response.json();
};
```

## Testing

### Manual Testing with curl

#### Get Report
```bash
curl http://localhost:8080/api/reports/1.2.840.113619.2.55.3.12345
```

#### Save Draft
```bash
curl -X POST http://localhost:8080/api/reports/draft \
  -H "Content-Type: application/json" \
  -d '{
    "studyInstanceUID": "1.2.840.113619.2.55.3.12345",
    "content": "Patient presents with..."
  }'
```

#### Submit Report
```bash
curl -X POST http://localhost:8080/api/reports/submit \
  -H "Content-Type: application/json" \
  -d '{
    "studyInstanceUID": "1.2.840.113619.2.55.3.12345",
    "content": "Final diagnosis: Normal chest X-ray"
  }'
```

### Test in Orthanc UI
1. Open Orthanc web interface: `http://localhost:8042`
2. Navigate to the study
3. Check for new Series with Modality="SR"
4. View DICOM tags to see report content in `TextValue`

## Configuration

No additional configuration required. Uses existing Orthanc connection:

```toml
[orthanc]
uri = "http://orthanc:8042"
```

## Error Handling

All endpoints return standard HTTP error codes:
- **400 Bad Request** - Invalid request body or missing required fields
- **404 Not Found** - Study or report not found
- **500 Internal Server Error** - Orthanc communication error or DICOM creation failure

Error responses:
```json
{
  "error": "Error message description"
}
```

## Security Considerations

1. **Authentication:** User ID extracted from auth context (if available)
2. **Authorization:** No explicit checks (inherits from API middleware)
3. **Validation:** Required field validation on all endpoints
4. **Data Integrity:** DICOM SR format ensures standard compliance

## Future Enhancements

- [ ] Report templates and auto-population
- [ ] Rich text formatting (HTML/Markdown)
- [ ] Digital signatures for submitted reports
- [ ] Report history and versioning
- [ ] Multi-user editing with conflict detection
- [ ] PDF export of submitted reports
- [ ] Integration with RIS/HIS systems
- [ ] Structured reporting with coded terms (SNOMED CT)

## Troubleshooting

### Report not persisting
- Check Orthanc is running: `curl http://localhost:8042/system`
- Verify network connectivity between API and Orthanc
- Check API logs for error messages
- Verify StudyInstanceUID exists in Orthanc

### Can't retrieve report after submission
- Query Orthanc directly: `curl http://localhost:8042/tools/find -d '{"Level":"Instance","Query":{"StudyInstanceUID":"1.2.840...","SOPClassUID":"1.2.840.10008.5.1.4.1.1.88.11"}}'`
- Check if SR instance exists in Orthanc UI
- Verify SOPClassUID matches Basic Text SR

### Old drafts not being deleted
- Check DeleteSRInstance function logs
- Verify instance ID is valid
- Confirm DELETE permission in Orthanc (no auth required by default)

## Module Dependencies

```
report/
├── report.go           # Data models
├── report_orthanc.go   # Orthanc client (no external deps)
├── report_api.go       # Gin HTTP handlers
└── README.md           # This file

External packages:
- github.com/gin-gonic/gin (HTTP framework)
- github.com/gojektech/heimdall (HTTP client with retry)
- github.com/google/uuid (UUID generation)
- github.com/sirupsen/logrus (Logging)
```

## License
Same as parent project (vindr-lab-api)

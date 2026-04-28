package report

import (
	"time"
)

// Report represents a radiologist's report for a study
type Report struct {
	ID               string    `json:"id"`
	StudyInstanceUID string    `json:"study_instance_uid"`
	Status           string    `json:"status"` // "draft" or "submitted"
	Content          string    `json:"content"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
	SubmittedAt      *time.Time `json:"submitted_at,omitempty"`
	UserID           string    `json:"user_id"`
	OrthancID        string    `json:"orthanc_id"` // Orthanc instance ID for the SR
}

// ReportDraftRequest represents a request to save a draft report
type ReportDraftRequest struct {
	StudyInstanceUID string `json:"studyInstanceUID" binding:"required"`
	Content          string `json:"content" binding:"required"`
	UserID           string `json:"userID"`
}

// ReportSubmitRequest represents a request to submit a final report
type ReportSubmitRequest struct {
	StudyInstanceUID string `json:"studyInstanceUID" binding:"required"`
	Content          string `json:"content" binding:"required"`
	UserID           string `json:"userID"`
}

// ReportResponse represents the API response for report operations
type ReportResponse struct {
	Success bool    `json:"success"`
	Message string  `json:"message"`
	Report  *Report `json:"report,omitempty"`
}

// UserReportEntry is a single user's report data stored in the V2 per-user format.
type UserReportEntry struct {
	Content   string `json:"content"`
	Status    string `json:"status"`
	Timestamp string `json:"timestamp"`
	ReportID  string `json:"report_id"`
}

// ReportMetaV2 is the top-level V2 metadata stored in Orthanc metadata key 1024.
type ReportMetaV2 struct {
	Users map[string]*UserReportEntry `json:"users"`
}

// ReportHistoryEntry is a single entry returned by the /history endpoint.
type ReportHistoryEntry struct {
	UserID    string `json:"user_id"`
	Content   string `json:"content"`
	Status    string `json:"status"`
	Timestamp string `json:"timestamp"`
	ReportID  string `json:"report_id"`
}

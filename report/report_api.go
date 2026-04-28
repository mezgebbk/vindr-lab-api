package report

import (
	"fmt"
	"net/http"
	"time"

	"vindr-lab-api/mw"
	"vindr-lab-api/utils"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type ReportAPI struct {
	tenantRouter *ReportTenantRouter
	logger       *zap.Logger
}

func NewReportAPI(tenantRouter *ReportTenantRouter, logger *zap.Logger) *ReportAPI {
	return &ReportAPI{
		tenantRouter: tenantRouter,
		logger:       logger,
	}
}

// orthanc resolves the per-hospital Orthanc client from the validated JWT
// in the gin context.  Returns an error (map to HTTP 403) on missing/unknown hospital_id.
func (api *ReportAPI) orthanc(c *gin.Context) (*ReportOrthanC, error) {
	auth := mw.GetAuthInfoFromGin(c)
	if auth == nil {
		return nil, fmt.Errorf("no auth info in context")
	}
	return api.tenantRouter.Get(auth.HospitalID)
}

func (api *ReportAPI) InitRoute(engine *gin.Engine, path string) {
	reportRoutes := engine.Group(path, mw.WrapAuthInfo(api.logger))
	{
		reportRoutes.GET("/:studyUID", api.GetReport)
		reportRoutes.GET("/:studyUID/history", api.GetAllReports)
		reportRoutes.POST("/draft", api.SaveDraft)
		reportRoutes.POST("/submit", api.SubmitReport)
	}
}

// GetReport retrieves the requesting user's own report entry for a study.
func (api *ReportAPI) GetReport(c *gin.Context) {
	studyUID := c.Param("studyUID")

	if studyUID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "studyUID is required"})
		return
	}

	orthanc, err := api.orthanc(c)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
		return
	}

	// Get requesting user's ID from auth context
	userID := "system"
	if authInfo := mw.GetAuthInfoFromGin(c); authInfo != nil {
		userID = authInfo.ID
	}

	// Find SR instances for this study
	instances, err := orthanc.FindReportSRByStudyUID(studyUID)
	if err != nil {
		utils.LogError(err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Error retrieving report"})
		return
	}

	// If no report exists at all
	if len(instances) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"status":           "none",
			"content":          "",
			"studyInstanceUID": studyUID,
			"user_id":          userID,
		})
		return
	}

	// Get the most recent report (last in list)
	latestInstanceID := instances[len(instances)-1]

	// Get this user's report entry
	content, status, timestamp, authorUserID, err := orthanc.GetSRContent(latestInstanceID, userID)
	if err != nil {
		utils.LogError(err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Error reading report content"})
		return
	}

	now := time.Now()
	report := &Report{
		ID:               uuid.New().String(),
		StudyInstanceUID: studyUID,
		Status:           status,
		Content:          content,
		OrthancID:        latestInstanceID,
		UserID:           authorUserID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	if status == "submitted" {
		if timestamp != "" {
			if t, parseErr := time.Parse(time.RFC3339, timestamp); parseErr == nil {
				report.SubmittedAt = &t
			} else {
				report.SubmittedAt = &now
			}
		} else {
			report.SubmittedAt = &now
		}
	}

	c.JSON(http.StatusOK, report)
}

// SaveDraft saves or updates a draft report
func (api *ReportAPI) SaveDraft(c *gin.Context) {
	var req ReportDraftRequest
	
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}

	if req.StudyInstanceUID == "" || req.Content == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "studyInstanceUID and content are required"})
		return
	}

	orthanc, err := api.orthanc(c)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
		return
	}

	// Get user ID from auth context
	userID := "system"
	if authInfo := mw.GetAuthInfoFromGin(c); authInfo != nil {
		userID = authInfo.ID
	}

	// Create/update draft (metadata will overwrite existing)
	orthancID, err := orthanc.CreateDICOMSR(req.StudyInstanceUID, req.Content, "draft", userID)
	if err != nil {
		utils.LogError(err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("Error saving draft: %s", err)})
		return
	}

	now := time.Now()
	report := &Report{
		ID:               uuid.New().String(),
		StudyInstanceUID: req.StudyInstanceUID,
		Status:           "draft",
		Content:          req.Content,
		OrthancID:        orthancID,
		UserID:           userID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	c.JSON(http.StatusOK, report)
}

// SubmitReport submits a final report
func (api *ReportAPI) SubmitReport(c *gin.Context) {
	var req ReportSubmitRequest
	
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}

	if req.StudyInstanceUID == "" || req.Content == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "studyInstanceUID and content are required"})
		return
	}

	orthanc, err := api.orthanc(c)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
		return
	}

	// Get user ID from auth context
	userID := "system"
	if authInfo := mw.GetAuthInfoFromGin(c); authInfo != nil {
		userID = authInfo.ID
	}

	// Create/update submitted report (metadata will overwrite draft)
	orthancID, err := orthanc.CreateDICOMSR(req.StudyInstanceUID, req.Content, "submitted", userID)
	if err != nil {
		utils.LogError(err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": fmt.Sprintf("Error submitting report: %s", err)})
		return
	}

	now := time.Now()
	report := &Report{
		ID:               uuid.New().String(),
		StudyInstanceUID: req.StudyInstanceUID,
		Status:           "submitted",
		Content:          req.Content,
		OrthancID:        orthancID,
		UserID:           userID,
		SubmittedAt:      &now,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	c.JSON(http.StatusOK, report)
}

// GetAllReports returns all per-user report entries for a study (admin /history endpoint).
func (api *ReportAPI) GetAllReports(c *gin.Context) {
	studyUID := c.Param("studyUID")

	if studyUID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "studyUID is required"})
		return
	}

	orthanc, err := api.orthanc(c)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
		return
	}

	instances, err := orthanc.FindReportSRByStudyUID(studyUID)
	if err != nil {
		utils.LogError(err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Error retrieving report"})
		return
	}

	if len(instances) == 0 {
		c.JSON(http.StatusOK, gin.H{
			"studyInstanceUID": studyUID,
			"reports":          []*ReportHistoryEntry{},
		})
		return
	}

	latestInstanceID := instances[len(instances)-1]
	reports, err := orthanc.GetAllUserReports(latestInstanceID)
	if err != nil {
		utils.LogError(err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Error reading reports"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"studyInstanceUID": studyUID,
		"reports":          reports,
	})
}

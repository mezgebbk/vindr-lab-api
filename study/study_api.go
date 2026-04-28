package study

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vindr-lab-api/constants"
	"vindr-lab-api/entities"
	"vindr-lab-api/mw"
	"vindr-lab-api/object"
	"vindr-lab-api/project"
	"vindr-lab-api/utils"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

var orthancUIDPrefixRegex = regexp.MustCompile(`(?i)^[a-f0-9-]{36}\.`)

type StudyAPI struct {
	studyStore      *StudyES
	taskStore       *TaskES
	projectStore    *project.ProjectES
	objectStore     *object.ObjectES
	tenantRouter    *TenantRouter // maps hospital_id JWT claim → per-hospital Orthanc client
	assignmentStore *AssignmentES // WL-1: dual-write target; nil-safe so callers can opt out
	Logger          *zap.Logger
}

func NewStudyAPI(studyStore *StudyES, taskStore *TaskES, projectStore *project.ProjectES, objectStore *object.ObjectES, tenantRouter *TenantRouter, assignmentStore *AssignmentES, logger *zap.Logger) (app *StudyAPI) {
	app = &StudyAPI{
		studyStore:      studyStore,
		taskStore:       taskStore,
		projectStore:    projectStore,
		objectStore:     objectStore,
		tenantRouter:    tenantRouter,
		assignmentStore: assignmentStore,
		Logger:          logger,
	}
	return app
}

func normalizeStudyInstanceUID(studyUID string) string {
	if orthancUIDPrefixRegex.MatchString(studyUID) {
		return studyUID[37:]
	}

	return studyUID
}

// orthanc resolves the per-hospital Orthanc client from the validated JWT
// in the gin context.  Returns HTTP 403 on missing or unknown hospital_id.
// Call this at the top of every handler that talks to Orthanc.
func (app *StudyAPI) orthanc(c *gin.Context) (*StudyOrthanC, error) {
	auth := mw.GetAuthInfoFromGin(c)
	if auth == nil {
		return nil, fmt.Errorf("no auth info in context")
	}
	return app.tenantRouter.Get(auth.HospitalID)
}

func (app *StudyAPI) InitRoute(engine *gin.Engine, path string) {
	group := engine.Group(path, mw.WrapAuthInfo(app.Logger))
	group.GET("", mw.ValidPerms(path, mw.PERM_R), app.FetchStudy)
	group.POST("", mw.ValidPerms(path, mw.PERM_C), app.CreateStudy)
	group.POST("/assign", mw.ValidPerms(path, mw.PERM_U), app.AssignStudies)
	group.POST("/unassign", mw.ValidPerms(path, mw.PERM_U), app.UnassignStudies)
	group.GET("/assignments", mw.ValidPerms(path, mw.PERM_R), app.GetStudyAssignments)
	group.GET("/worklist", mw.ValidPerms(path, mw.PERM_R), app.GetRadiologistWorklist)
	group.POST("/delete_clinical", mw.ValidPerms(path, mw.PERM_D), app.DeleteClinicalStudies)
	group.GET("/clinical", mw.ValidPerms(path, mw.PERM_R), app.GetClinicalStudyUIDs)
	// WL-3: one-shot migration endpoint.  Reads existing Orthanc-metadata
	// assignments and writes them to the ES store.  Idempotent — safe to
	// re-run.  Requires update permission on `studies` because it mutates
	// workflow data (it does not modify Orthanc, only ES).
	group.POST("/_backfill_assignments", mw.ValidPerms(path, mw.PERM_U), app.BackfillAssignments)
	group.GET("/:id", mw.ValidPerms(path, mw.PERM_R), app.GetStudy)
	group.PUT("/:id", mw.ValidPerms(path, mw.PERM_U), app.UpdateStudy)
	group.POST("/delete_many", mw.ValidPerms(path, mw.PERM_D), app.DeleteManyStudies)
}

type AssignStudiesRequest struct {
	StudyInstanceUIDs []string `json:"study_instance_uids"`
	AssigneeID        string   `json:"assignee_id"`
	Priority          string   `json:"priority"`
	Notes             string   `json:"notes"`
	ForceReassign     bool     `json:"force_reassign"`
}

// maxBulkStudyOperations caps how many study UIDs a single bulk
// assign/unassign/delete request may contain.  Without this bound a single
// API call could trigger thousands of Orthanc round-trips in a tight loop,
// blocking other radiologists and risking request-timeout cascades.
const maxBulkStudyOperations = 200

func (app *StudyAPI) AssignStudies(c *gin.Context) {
	resp := entities.NewResponse()

	orthanc, err := app.orthanc(c)
	if err != nil {
		app.Logger.Warn("AssignStudies: tenant routing failed", zap.Error(err))
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusForbidden, resp)
		return
	}

	var req AssignStudiesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	if len(req.StudyInstanceUIDs) == 0 || req.AssigneeID == "" {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}
	if len(req.StudyInstanceUIDs) > maxBulkStudyOperations {
		resp.ErrorCode = constants.ServerInvalidData
		resp.Data = kvStr2Inf{"error": fmt.Sprintf("too many studies: max %d per request", maxBulkStudyOperations)}
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	assigned := make([]string, 0)
	failed := make([]string, 0)
	reassigned := make([]map[string]string, 0) // tracks studies silently reassigned from another user

	app.Logger.Info("Assigning studies",
		zap.Int("study_count", len(req.StudyInstanceUIDs)),
		zap.String("assignee_id", req.AssigneeID),
		zap.Bool("force_reassign", req.ForceReassign),
	)

	for _, studyUID := range req.StudyInstanceUIDs {
		if studyUID == "" {
			continue
		}
		// Always strip the VinLab project UUID prefix before writing the assignment.
		// This guarantees the metadata is stored on the canonical clinical Orthanc
		// record regardless of whether the caller supplied a prefixed or clean UID.
		normalizedUID := normalizeStudyInstanceUID(studyUID)

		// Check whether the study is already assigned to someone else.
		existing, err := orthanc.GetStudyAssignment(normalizedUID)
		if err != nil {
			app.Logger.Warn("Could not read existing assignment, proceeding with write",
				zap.String("normalized_uid", normalizedUID),
				zap.Error(err),
			)
		}
		if existing != nil && existing.AssigneeID != "" && existing.AssigneeID != req.AssigneeID {
			if !req.ForceReassign {
				// Return conflict so the caller (UI) can show a warning and set force_reassign=true.
				resp.ErrorCode = constants.ServerFailed
				resp.Data = kvStr2Inf{
					"conflict":            "already_assigned",
					"current_assignee_id": existing.AssigneeID,
					"study_instance_uid":  normalizedUID,
				}
				c.JSON(http.StatusConflict, resp)
				return
			}
			// force_reassign=true: proceed but record the transition for audit.
			reassigned = append(reassigned, map[string]string{
				"study_instance_uid":  normalizedUID,
				"previous_assignee_id": existing.AssigneeID,
			})
			app.Logger.Warn("Force-reassigning study from another user",
				zap.String("normalized_uid", normalizedUID),
				zap.String("from_assignee", existing.AssigneeID),
				zap.String("to_assignee", req.AssigneeID),
			)
		}

		if err := orthanc.SetStudyAssignment(normalizedUID, req.AssigneeID, req.Priority, req.Notes); err != nil {
			utils.LogError(err)
			app.Logger.Error("Failed to assign study",
				zap.String("study_uid", studyUID),
				zap.String("normalized_uid", normalizedUID),
				zap.String("assignee_id", req.AssigneeID),
				zap.Error(err),
			)
			failed = append(failed, studyUID)
			continue
		}

		// WL-2: mirror the assignment to Elasticsearch so the worklist
		// query path can be migrated off Orthanc-metadata scans.  The ES
		// write is best-effort — Orthanc remains source-of-truth until
		// WL-4, so a transient ES failure here only loses the speedup,
		// not the data.  Logged at WARN so it is visible in production.
		if app.assignmentStore != nil {
			actorID := ""
			if actor := mw.GetAuthInfoFromGin(c); actor != nil {
				actorID = actor.ID
			}
			esErr := app.assignmentStore.Set(Assignment{
				StudyInstanceUID: normalizedUID,
				AssigneeID:       req.AssigneeID,
				AssignedBy:       actorID,
				Priority:         req.Priority,
				Notes:            req.Notes,
				AssignedAt:       time.Now().UTC().Format(time.RFC3339),
			})
			if esErr != nil {
				app.Logger.Warn("ES dual-write failed for assignment (Orthanc write succeeded)",
					zap.String("normalized_uid", normalizedUID),
					zap.String("assignee_id", req.AssigneeID),
					zap.Error(esErr),
				)
			}
		}

		app.Logger.Info("Successfully assigned study",
			zap.String("study_uid", studyUID),
			zap.String("normalized_uid", normalizedUID),
			zap.String("assignee_id", req.AssigneeID),
		)
		assigned = append(assigned, studyUID)
	}

	resp.Data = kvStr2Inf{
		"assigned":   assigned,
		"failed":     failed,
		"reassigned": reassigned,
	}

	c.JSON(http.StatusOK, resp)
}

type UnassignStudiesRequest struct {
	StudyInstanceUIDs []string `json:"study_instance_uids"`
}

func (app *StudyAPI) UnassignStudies(c *gin.Context) {
	resp := entities.NewResponse()

	orthanc, err := app.orthanc(c)
	if err != nil {
		app.Logger.Warn("UnassignStudies: tenant routing failed", zap.Error(err))
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusForbidden, resp)
		return
	}

	var req UnassignStudiesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	if len(req.StudyInstanceUIDs) == 0 {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}
	if len(req.StudyInstanceUIDs) > maxBulkStudyOperations {
		resp.ErrorCode = constants.ServerInvalidData
		resp.Data = kvStr2Inf{"error": fmt.Sprintf("too many studies: max %d per request", maxBulkStudyOperations)}
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	unassigned := make([]string, 0)
	failed := make([]string, 0)

	app.Logger.Info("Unassigning studies",
		zap.Int("study_count", len(req.StudyInstanceUIDs)),
	)

	for _, studyUID := range req.StudyInstanceUIDs {
		if studyUID == "" {
			continue
		}
		// Normalize before deleting — mirrors the normalization done during assignment
		// so we always target the clinical Orthanc record.
		normalizedUID := normalizeStudyInstanceUID(studyUID)
		if err := orthanc.DeleteStudyAssignment(normalizedUID); err != nil {
			utils.LogError(err)
			app.Logger.Error("Failed to unassign study",
				zap.String("study_uid", studyUID),
				zap.String("normalized_uid", normalizedUID),
				zap.Error(err),
			)
			failed = append(failed, studyUID)
			continue
		}

		// WL-2: mirror the unassign into the ES store as a soft-delete
		// (active=false).  Best-effort: Orthanc-metadata is still
		// source-of-truth, and a stale active=true row in ES will be
		// reconciled by the next backfill or the next reassignment.
		if app.assignmentStore != nil {
			if esErr := app.assignmentStore.Deactivate(normalizedUID); esErr != nil {
				app.Logger.Warn("ES dual-write failed for unassign (Orthanc delete succeeded)",
					zap.String("normalized_uid", normalizedUID),
					zap.Error(esErr),
				)
			}
		}

		app.Logger.Info("Successfully unassigned study",
			zap.String("study_uid", studyUID),
			zap.String("normalized_uid", normalizedUID),
		)
		unassigned = append(unassigned, studyUID)
	}

	resp.Data = kvStr2Inf{
		"unassigned": unassigned,
		"failed":     failed,
	}

	c.JSON(http.StatusOK, resp)
}

func (app *StudyAPI) GetStudyAssignments(c *gin.Context) {
	resp := entities.NewResponse()

	orthanc, err := app.orthanc(c)
	if err != nil {
		app.Logger.Warn("GetStudyAssignments: tenant routing failed", zap.Error(err))
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusForbidden, resp)
		return
	}

	studyUIDs := c.QueryArray("study_instance_uid")
	if len(studyUIDs) == 0 {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}
	if len(studyUIDs) > maxBulkStudyOperations {
		resp.ErrorCode = constants.ServerInvalidData
		resp.Data = kvStr2Inf{"error": fmt.Sprintf("too many studies: max %d per request", maxBulkStudyOperations)}
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	app.Logger.Info("Fetching study assignments",
		zap.Int("study_count", len(studyUIDs)),
		zap.Strings("study_uids", studyUIDs),
	)

	assignments := make(map[string]string)
	for _, studyUID := range studyUIDs {
		if studyUID == "" {
			continue
		}
		assignment, err := orthanc.GetStudyAssignment(studyUID)
		if err != nil {
			utils.LogError(err)
			app.Logger.Error("Failed to get study assignment",
				zap.String("study_uid", studyUID),
				zap.Error(err),
			)
			continue
		}
		if assignment != nil {
			app.Logger.Debug("Found assignment",
				zap.String("study_uid", studyUID),
				zap.String("assignee_id", assignment.AssigneeID),
			)
			assignments[studyUID] = assignment.AssigneeID
		}
	}

	app.Logger.Info("Retrieved study assignments",
		zap.Int("assignment_count", len(assignments)),
	)

	resp.Data = assignments
	c.JSON(http.StatusOK, resp)
}

// worklistMaxConcurrent caps the per-request goroutine pool used to fan
// out per-study Orthanc fetches in both the ES fast path and the
// Orthanc-scan fallback.  Orthanc handles this comfortably; raising it
// further trades request latency for noisy-neighbour risk.
const worklistMaxConcurrent = 16

// GetRadiologistWorklist returns the studies assigned to the calling
// radiologist, enriched with assignment metadata and a count of prior
// studies for the same patient.  The endpoint shape (response keys
// `_assignment` and `_priors_count` per study, plus the priority/TAT
// sort) is contract-stable — both the ES fast path and the legacy
// Orthanc-scan path produce identical JSON for the same input.
//
// Routing logic:
//
//   1. If the AssignmentES store is wired AND the index has any active
//      assignments, query ES by assignee — a single indexed lookup that
//      runs in ~50ms regardless of total study count in Orthanc.
//   2. Otherwise (no store, query failure, or empty global index) fall
//      back to the legacy GetAllStudies scan.  This guarantees correct
//      output even before the operator runs the WL-3 backfill.
//
// The fallback path is identical to the pre-WL-4 implementation, so a
// regression in the fast path can never produce empty worklists — at
// worst it slows the request down to the pre-WL-4 baseline.
func (app *StudyAPI) GetRadiologistWorklist(c *gin.Context) {
	resp := entities.NewResponse()

	orthanc, err := app.orthanc(c)
	if err != nil {
		app.Logger.Warn("GetRadiologistWorklist: tenant routing failed", zap.Error(err))
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusForbidden, resp)
		return
	}

	authInfo := mw.GetAuthInfoFromGin(c)
	if authInfo == nil || authInfo.ID == "" {
		app.Logger.Error("No authenticated user found in worklist request")
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusUnauthorized, resp)
		return
	}
	currentUserID := authInfo.ID

	app.Logger.Info("Fetching worklist for radiologist",
		zap.String("user_id", currentUserID),
		zap.String("username", authInfo.Username),
	)

	startedAt := time.Now()
	source := "es"
	assignedStudies, err := app.tryWorklistFromES(currentUserID, orthanc)
	if err != nil {
		app.Logger.Warn("ES worklist path failed, falling back to Orthanc scan",
			zap.String("user_id", currentUserID),
			zap.Error(err),
		)
		assignedStudies = nil
	}
	if assignedStudies == nil {
		// nil signals "ES not available / not populated" — fall back.
		// An empty (non-nil) slice from the ES path means the user
		// genuinely has zero assignments and we must NOT fall back.
		source = "orthanc-scan"
		assignedStudies, err = app.worklistFromOrthancScan(currentUserID, orthanc)
		if err != nil {
			app.Logger.Error("Worklist failed", zap.Error(err))
			resp.ErrorCode = constants.ServerError
			c.JSON(http.StatusInternalServerError, resp)
			return
		}
	}

	assignedStudies = sortWorklistByPriority(assignedStudies)

	app.Logger.Info("Worklist returned",
		zap.String("user_id", currentUserID),
		zap.String("source", source),
		zap.Int("count", len(assignedStudies)),
		zap.Duration("took", time.Since(startedAt)),
	)

	resp.Data = assignedStudies
	c.JSON(http.StatusOK, resp)
}

// tryWorklistFromES is the WL-4 fast path: one ES query for the user's
// active assignments, then a parallel fan-out to fetch only those
// studies from Orthanc and compute priors.  Total work is bounded by
// the number of assignments (typically 10–50), not the total study
// count in the system.
//
// Returns:
//   - (nil, nil) → ES is empty globally (never backfilled).  Caller
//     MUST fall back to the Orthanc-scan path.
//   - (nil, err) → ES query failed.  Caller falls back.
//   - ([]assignedStudy, nil) → result, possibly empty.  Empty means the
//     user truly has no assignments; do NOT fall back.
func (app *StudyAPI) tryWorklistFromES(currentUserID string, orthanc *StudyOrthanC) ([]map[string]interface{}, error) {
	if app.assignmentStore == nil {
		return nil, nil
	}

	totalActive, err := app.assignmentStore.TotalActiveCount()
	if err != nil {
		return nil, fmt.Errorf("ES count query failed: %w", err)
	}
	if totalActive == 0 {
		// Global empty — most likely the operator has not yet run the
		// WL-3 backfill.  Fall back so radiologists still see their
		// assignments, even if slowly.
		return nil, nil
	}

	assignments, _, err := app.assignmentStore.QueryByAssignee(currentUserID, 0, 1000)
	if err != nil {
		return nil, fmt.Errorf("ES query-by-assignee failed: %w", err)
	}

	// Empty (non-nil) slice short-circuits: user has no assignments.
	// Distinguishable from the global-empty case above by totalActive>0.
	if len(assignments) == 0 {
		return []map[string]interface{}{}, nil
	}

	type enrichedStudy = map[string]interface{}
	results := make([]enrichedStudy, len(assignments))
	sem := make(chan struct{}, worklistMaxConcurrent)
	var wg sync.WaitGroup

	for idx, asgn := range assignments {
		wg.Add(1)
		go func(slot int, asgn Assignment) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			orthancStudyID, err := orthanc.ResolveOrthancStudyID(asgn.StudyInstanceUID)
			if err != nil {
				// ES has an assignment for a study that is no longer in
				// Orthanc.  Could happen if the study was deleted out of
				// band.  Log and skip — do NOT fall through to a full
				// scan, that would defeat the WL-4 speedup.
				app.Logger.Warn("Worklist: assignment in ES has no matching Orthanc study",
					zap.String("study_uid", asgn.StudyInstanceUID),
					zap.Error(err),
				)
				return
			}

			study, err := orthanc.GetStudyDetails(orthancStudyID)
			if err != nil {
				app.Logger.Warn("Worklist: failed to fetch study details",
					zap.String("orthanc_id", orthancStudyID),
					zap.Error(err),
				)
				return
			}

			patientTags, _ := study["PatientMainDicomTags"].(map[string]interface{})
			currentPatientID, _ := patientTags["PatientID"].(string)
			mainTags, _ := study["MainDicomTags"].(map[string]interface{})
			currentStudyDate, _ := mainTags["StudyDate"].(string)

			priorsCount := 0
			if currentPatientID != "" && currentStudyDate != "" {
				if n, perr := orthanc.CountPriorStudies(currentPatientID, currentStudyDate, orthancStudyID); perr == nil {
					priorsCount = n
				}
				// Priors errors are non-fatal — the dashboard tolerates
				// _priors_count = 0.  The worklist itself is correct.
			}

			enriched := make(enrichedStudy, len(study)+2)
			for k, v := range study {
				enriched[k] = v
			}
			enriched["_assignment"] = map[string]interface{}{
				"priority":    asgn.Priority,
				"assigned_at": asgn.AssignedAt,
				"assignee_id": asgn.AssigneeID,
			}
			enriched["_priors_count"] = priorsCount

			results[slot] = enriched
		}(idx, asgn)
	}
	wg.Wait()

	out := make([]enrichedStudy, 0, len(results))
	for _, r := range results {
		if r != nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// worklistFromOrthancScan is the legacy slow path: scan every study in
// Orthanc and filter by per-study metadata-key-1025 assignment.  Kept
// in place as a correctness backstop for when ES has not been
// backfilled or is unreachable.  Behaviour is identical to the
// pre-WL-4 GetRadiologistWorklist body.
func (app *StudyAPI) worklistFromOrthancScan(currentUserID string, orthanc *StudyOrthanC) ([]map[string]interface{}, error) {
	allStudies, err := orthanc.GetAllStudies()
	if err != nil {
		app.Logger.Error("Failed to fetch studies from Orthanc",
			zap.Error(err),
		)
		return nil, err
	}

	app.Logger.Info("Retrieved all studies from Orthanc",
		zap.Int("total_studies", len(allStudies)),
	)

	// Build patient→study map for priors computation (patient_id → list of {orthancID, studyDate})
	type studyDateEntry struct {
		id   string
		date string
	}
	patientStudyMap := make(map[string][]studyDateEntry)
	for _, s := range allStudies {
		sID, _ := s["ID"].(string)
		pts, _ := s["PatientMainDicomTags"].(map[string]interface{})
		mts, _ := s["MainDicomTags"].(map[string]interface{})
		if sID == "" || pts == nil || mts == nil {
			continue
		}
		pid, _ := pts["PatientID"].(string)
		sd, _ := mts["StudyDate"].(string)
		if pid != "" {
			patientStudyMap[pid] = append(patientStudyMap[pid], studyDateEntry{id: sID, date: sd})
		}
	}

	// Pre-build the set of non-prefixed (clinical) StudyInstanceUIDs that
	// exist in Orthanc.  Any project record (UUID-prefixed UID) whose clean
	// counterpart is already in this set is skipped from the goroutine loop:
	// the deduplication block would discard it anyway, but processing it
	// wastes up to 4 Orthanc HTTP round-trips per duplicate study.
	clinicalUIDsInOrthanc := make(map[string]bool, len(allStudies))
	for _, s := range allStudies {
		mt, _ := s["MainDicomTags"].(map[string]interface{})
		if mt == nil {
			continue
		}
		uid, _ := mt["StudyInstanceUID"].(string)
		if uid == "" {
			continue
		}
		normUID := normalizeStudyInstanceUID(uid)
		if normUID == uid { // not prefixed — this IS a clinical record
			clinicalUIDsInOrthanc[uid] = true
		}
	}

	// Filter studies assigned to this radiologist and enrich with
	// assignment + priors data.
	//
	// PERFORMANCE: previously this loop was sequential — each iteration
	// made TWO HTTP calls to Orthanc (FindObjectByUID + metadata GET) to
	// resolve the assignment for one study, so 39 studies serialised into
	// ~78 round-trips and the worklist took ~1.5s server-side.
	//
	// We now run the per-study lookups in parallel with a small worker
	// pool.  Orthanc handles ~16 concurrent requests comfortably; cap is
	// kept conservative so we don't starve other concurrent users.  Each
	// goroutine writes to its own pre-allocated slot, so no mutex is
	// needed; we collect non-nil results into the final slice afterwards.
	type enrichedStudy = map[string]interface{}
	results := make([]enrichedStudy, len(allStudies))
	const maxConcurrent = 16
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup

	for idx, study := range allStudies {
		studyID, ok := study["ID"].(string)
		if !ok || studyID == "" {
			continue
		}
		mainTags, ok := study["MainDicomTags"].(map[string]interface{})
		if !ok {
			continue
		}
		studyUID, ok := mainTags["StudyInstanceUID"].(string)
		if !ok || studyUID == "" {
			continue
		}

		// Skip project records (UUID-prefixed UID) when the clinical counterpart
		// already exists in Orthanc.  The deduplication block would remove the
		// project record anyway; skipping it here avoids unnecessary Orthanc calls.
		normalizedForCheck := normalizeStudyInstanceUID(studyUID)
		if normalizedForCheck != studyUID && clinicalUIDsInOrthanc[normalizedForCheck] {
			app.Logger.Debug("Skipping project record — clinical counterpart present",
				zap.String("study_id", studyID),
				zap.String("prefixed_uid", studyUID),
				zap.String("clinical_uid", normalizedForCheck),
			)
			continue
		}

		wg.Add(1)
		go func(slot int, study enrichedStudy, studyID, studyUID string,
			mainTags map[string]interface{}) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			normalizedUID := normalizeStudyInstanceUID(studyUID)
			lookupUIDs := []string{studyUID}
			if normalizedUID != studyUID {
				lookupUIDs = append(lookupUIDs, normalizedUID)
			}

			// Fetch the assignment record for this study.  Try the raw UID
			// first then the normalized form (without the optional 36-char
			// VinLab project prefix); whichever matches first wins.
			var assignment *StudyAssignmentData
			for _, lookupUID := range lookupUIDs {
				asgn, err := orthanc.GetStudyAssignment(lookupUID)
				if err != nil {
					app.Logger.Debug("Failed to get assignment for study UID",
						zap.String("study_uid", lookupUID),
						zap.Error(err),
					)
					continue
				}
				if asgn != nil {
					assignment = asgn
					break
				}
			}

			// Only include if assigned to the calling radiologist
			if assignment == nil || assignment.AssigneeID != currentUserID {
				return
			}

			app.Logger.Debug("Including study in worklist",
				zap.String("study_id", studyID),
				zap.String("study_uid", studyUID),
				zap.String("normalized_uid", normalizedUID),
			)

			// Priors: count same-patient studies with an earlier StudyDate.
			// patientStudyMap is built before we spawn goroutines and is
			// only read here, so no synchronisation is needed.
			patientTags, _ := study["PatientMainDicomTags"].(map[string]interface{})
			currentPatientID, _ := patientTags["PatientID"].(string)
			currentStudyDate, _ := mainTags["StudyDate"].(string)
			priorsCount := 0
			for _, entry := range patientStudyMap[currentPatientID] {
				if entry.id != studyID && entry.date != "" && currentStudyDate != "" && entry.date < currentStudyDate {
					priorsCount++
				}
			}

			enriched := make(enrichedStudy, len(study)+2)
			for k, v := range study {
				enriched[k] = v
			}
			enriched["_assignment"] = map[string]interface{}{
				"priority":    assignment.Priority,
				"assigned_at": assignment.AssignedAt,
				"assignee_id": assignment.AssigneeID,
			}
			enriched["_priors_count"] = priorsCount

			// Each goroutine owns a unique slot — no race possible.
			results[slot] = enriched
		}(idx, study, studyID, studyUID, mainTags)
	}
	wg.Wait()

	// Compact: collect non-nil slots in original order.  Preserving
	// order keeps the dedupe step deterministic across requests.
	assignedStudies := make([]enrichedStudy, 0, len(results))
	for _, r := range results {
		if r != nil {
			assignedStudies = append(assignedStudies, r)
		}
	}

	// Deduplicate by normalized StudyInstanceUID.
	// Orthanc may hold multiple records for the same study when it has been
	// uploaded in parts or re-uploaded (different AccessionNumbers, same patient
	// same date). The DICOM standard guarantees that StudyInstanceUID is the
	// unique identifier for a study; we normalise it (strip the VinLab project
	// prefix if present) and keep only the record with the highest instance
	// count so the radiologist sees complete data.
	{
		type dedupeEntry struct {
			idx        int
			instances  int
			isPrefixed bool // true when the record's UID carries a VinLab project UUID prefix
		}
		seen := make(map[string]dedupeEntry, len(assignedStudies))
		deduped := make([]map[string]interface{}, 0, len(assignedStudies))

		instanceCount := func(study map[string]interface{}) int {
			mt, _ := study["MainDicomTags"].(map[string]interface{})
			if mt == nil {
				return 0
			}
			if v, ok := mt["NumberOfStudyRelatedInstances"].(string); ok && v != "" {
				n, _ := strconv.Atoi(v)
				return n
			}
			// Fall back to series list length
			if series, ok := study["Series"].([]interface{}); ok {
				return len(series)
			}
			return 0
		}

		for _, study := range assignedStudies {
			mt, _ := study["MainDicomTags"].(map[string]interface{})
			if mt == nil {
				deduped = append(deduped, study)
				continue
			}
			uid, _ := mt["StudyInstanceUID"].(string)
			normUID := normalizeStudyInstanceUID(uid)
			// A UID differs from its normalised form only when it carries the
			// VinLab project UUID prefix (uploaded via My Projects).
			newIsPrefixed := uid != normUID

			cnt := instanceCount(study)
			if entry, exists := seen[normUID]; exists {
				// Prefer the non-prefixed (clinical) record so the viewer gets a
				// standard DICOM UID that Orthanc's QIDO-RS can match.
				// When both records are the same type, keep the one with more instances.
				replace := (entry.isPrefixed && !newIsPrefixed) ||
					(entry.isPrefixed == newIsPrefixed && cnt > entry.instances)
				if replace {
					deduped[entry.idx] = study
					seen[normUID] = dedupeEntry{idx: entry.idx, instances: cnt, isPrefixed: newIsPrefixed}
				}
			} else {
				seen[normUID] = dedupeEntry{idx: len(deduped), instances: cnt, isPrefixed: newIsPrefixed}
				deduped = append(deduped, study)
			}
		}
		assignedStudies = deduped
	}

	app.Logger.Info("Worklist filtered for radiologist",
		zap.String("user_id", currentUserID),
		zap.Int("assigned_studies", len(assignedStudies)),
		zap.Int("total_studies", len(allStudies)),
	)

	return assignedStudies, nil
}

	// Sort by priority rank asc, then TAT deadline asc (overdue first within each group)
	priRank := map[string]int{"stat": 1, "urgent": 2, "normal": 3, "routine": 4}
	tatHrs := map[string]float64{"stat": 1, "urgent": 2, "normal": 24, "routine": 48}
	sort.SliceStable(assignedStudies, func(i, j int) bool {
		ai, _ := assignedStudies[i]["_assignment"].(map[string]interface{})
		aj, _ := assignedStudies[j]["_assignment"].(map[string]interface{})
		pi := strings.ToLower(fmt.Sprintf("%v", ai["priority"]))
		pj := strings.ToLower(fmt.Sprintf("%v", aj["priority"]))
		ri := priRank[pi]; if ri == 0 { ri = 5 }
		rj := priRank[pj]; if rj == 0 { rj = 5 }
		if ri != rj { return ri < rj }
		// Secondary: TAT deadline ascending
		hi := tatHrs[pi]; if hi == 0 { hi = 24 }
		hj := tatHrs[pj]; if hj == 0 { hj = 24 }
		ati, _ := ai["assigned_at"].(string)
		atj, _ := aj["assigned_at"].(string)
		if ati == "" { return false }
		if atj == "" { return true }
		ti, erri := time.Parse(time.RFC3339, ati)
		tj, errj := time.Parse(time.RFC3339, atj)
		if erri != nil || errj != nil { return ati < atj }
		di := ti.Add(time.Duration(hi * float64(time.Hour)))
		dj := tj.Add(time.Duration(hj * float64(time.Hour)))
		return di.Before(dj)
	})

	resp.Data = assignedStudies

	c.JSON(http.StatusOK, resp)
}

type DeleteClinicalStudiesRequest struct {
	StudyIDs             []string `json:"study_ids"`
	StudyInstanceUIDs    []string `json:"study_instance_uids"`
}

func (app *StudyAPI) DeleteClinicalStudies(c *gin.Context) {
	resp := entities.NewResponse()

	orthanc, err := app.orthanc(c)
	if err != nil {
		app.Logger.Warn("DeleteClinicalStudies: tenant routing failed", zap.Error(err))
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusForbidden, resp)
		return
	}

	var req DeleteClinicalStudiesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	if len(req.StudyIDs) == 0 {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}
	if len(req.StudyIDs) > maxBulkStudyOperations {
		resp.ErrorCode = constants.ServerInvalidData
		resp.Data = kvStr2Inf{"error": fmt.Sprintf("too many studies: max %d per request", maxBulkStudyOperations)}
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	app.Logger.Info("Deleting clinical studies",
		zap.Int("study_count", len(req.StudyIDs)),
		zap.Strings("study_ids", req.StudyIDs),
	)

	deleted := 0
	failed := 0

	for i, studyID := range req.StudyIDs {
		if studyID == "" {
			continue
		}

		// Get StudyInstanceUID for metadata cleanup
		var studyUID string
		if i < len(req.StudyInstanceUIDs) {
			studyUID = req.StudyInstanceUIDs[i]
		}

		app.Logger.Info("Deleting study from Orthanc",
			zap.String("study_id", studyID),
			zap.String("study_uid", studyUID),
		)

		// Delete from Orthanc
		if err := orthanc.DeleteStudy(studyID); err != nil {
			app.Logger.Error("Failed to delete study from Orthanc",
				zap.String("study_id", studyID),
				zap.Error(err),
			)
			failed++
			continue
		}

		// Clean up assignment metadata (best effort)
		if studyUID != "" {
			if err := orthanc.DeleteStudyAssignment(studyUID); err != nil {
				app.Logger.Warn("Failed to delete assignment metadata",
					zap.String("study_uid", studyUID),
					zap.Error(err),
				)
			}
		}

		app.Logger.Info("Successfully deleted study",
			zap.String("study_id", studyID),
		)
		deleted++
	}

	app.Logger.Info("Clinical studies deletion complete",
		zap.Int("deleted", deleted),
		zap.Int("failed", failed),
	)

	resp.Data = kvStr2Inf{
		"deleted": deleted,
		"failed":  failed,
	}

	c.JSON(http.StatusOK, resp)
}

// clinicalStudyUIDsMaxPageSize caps a single page of clinical UIDs.
// Callers paginate using ?from=&size= query params.  The previous
// hard-coded limit of 10000 silently truncated results once a tenant
// crossed that threshold — a real risk in a multi-hospital cloud PACS.
const clinicalStudyUIDsMaxPageSize = 1000

func (app *StudyAPI) GetClinicalStudyUIDs(c *gin.Context) {
	resp := entities.NewResponse()

	from, _ := strconv.Atoi(c.DefaultQuery("from", "0"))
	if from < 0 {
		from = 0
	}
	size, _ := strconv.Atoi(c.DefaultQuery("size", "500"))
	if size <= 0 {
		size = 500
	}
	if size > clinicalStudyUIDsMaxPageSize {
		size = clinicalStudyUIDsMaxPageSize
	}

	studies, esReturn, err := app.studyStore.GetSlice(nil, "_exists_:project_id", from, size, "", nil)
	if err != nil {
		utils.LogError(err)
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	uids := make([]string, 0, len(studies))
	for _, s := range studies {
		// ES already stores the prefixed UID (project_id.original_uid) — return as-is
		if s.DICOMTags != nil && len(s.DICOMTags.StudyInstanceUID) > 0 {
			uids = append(uids, s.DICOMTags.StudyInstanceUID[0])
		}
	}

	total := len(uids)
	if esReturn.Hits.Total.Value > 0 {
		total = esReturn.Hits.Total.Value
	}

	resp.Data = kvStr2Inf{
		"uids":     uids,
		"from":     from,
		"size":     size,
		"total":    total,
		"has_more": from+len(uids) < total,
	}
	c.JSON(http.StatusOK, resp)
}

func (app *StudyAPI) FetchStudy(c *gin.Context) {
	resp := entities.NewResponse()

	queries, searchQuery, from, size, sort, aggs := utils.ConvertGinRequestToParams(c)

	studies := make([]Study, 0)
	studies, esReturn, err := app.studyStore.GetSlice(queries, searchQuery, from, size, sort, aggs)

	if searchQuery == "" && sort == "" {
		sort = "-created"
	}

	if err != nil {
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	if esReturn.Aggregations != nil {
		for _, agg := range aggs {
			v := *esReturn.Aggregations
			arrMap := make(map[string]interface{})
			for _, bucket := range v[agg].Buckets {
				arrMap[bucket.Key] = bucket.DocCount
			}
			resp.Agg = &kvStr2Inf{
				agg: arrMap,
			}
		}
	}

	resp.Data = studies
	resp.Count = esReturn.Hits.Total.Value

	c.JSON(http.StatusOK, resp)
}

func (app *StudyAPI) GetStudy(c *gin.Context) {
	resp := entities.NewResponse()

	orthanc, err := app.orthanc(c)
	if err != nil {
		app.Logger.Warn("GetStudy: tenant routing failed", zap.Error(err))
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusForbidden, resp)
		return
	}

	studyID := c.Param(constants.ParamID)
	if studyID == "" {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	study, _, err := app.studyStore.Get(nil, fmt.Sprintf("_id:%s", studyID))
	if err != nil {
		utils.LogError(err)
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	studyUID := ""
	if study.DICOMTags != nil && len(study.DICOMTags.StudyInstanceUID) > 0 {
		studyUID = study.DICOMTags.StudyInstanceUID[0]
	}

	if studyUID != "" {
		prefixedUID := fmt.Sprintf("%s.%s", study.ProjectID, studyUID)
		oStudyID, err := orthanc.FindObjectByUID("Study", prefixedUID)
		if err != nil {
			oStudyID, err = orthanc.FindObjectByUID("Study", studyUID)
		}
		if err != nil {
			utils.LogError(err)
		} else {
			utils.LogInfo("Orthanc study id %s", oStudyID)
		}
	} else {
		utils.LogInfo("StudyInstanceUID missing for study %s", study.ID)
	}

	resp.Data = study

	c.JSON(http.StatusOK, resp)
}

func (app *StudyAPI) CreateStudy(c *gin.Context) {

	resp := entities.NewResponse()

	var study Study
	err := c.ShouldBindJSON(&study)

	if err != nil {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	} else {
		if !IsValidStatus(study.Status) {
			resp.ErrorCode = constants.ServerInvalidData
			c.JSON(http.StatusBadRequest, resp)
			return
		}

		newID := uuid.New().String()
		study.ID = newID

		err := app.studyStore.Create(study)
		if err != nil {
			resp.ErrorCode = constants.ServerError
			c.JSON(http.StatusInternalServerError, resp)
			return
		}

		ret := make(map[string]interface{}, 0)
		ret[constants.ParamID] = newID
		resp.Data = ret
	}

	c.JSON(http.StatusOK, resp)
}

// allowedStudyUpdateFields is the whitelist of keys clients may set on a study.
// Any field not in this map is silently dropped — never trust client-supplied
// keys to flow directly into the index.  The status value, when present, is
// validated against the canonical set in study.go (IsValidStatus).
var allowedStudyUpdateFields = map[string]bool{
	"status":   true,
	"priority": true,
	"notes":    true,
	"tags":     true,
}

func (app *StudyAPI) UpdateStudy(c *gin.Context) {
	resp := entities.NewResponse()

	studyID := c.Param(constants.ParamID)
	if studyID == "" {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	rawUpdate := make(map[string]interface{})
	if err := c.ShouldBindJSON(&rawUpdate); err != nil {
		utils.LogError(err)
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	// Build a sanitized update map with only whitelisted fields.
	updateMap := make(map[string]interface{}, len(rawUpdate))
	for k, v := range rawUpdate {
		if !allowedStudyUpdateFields[k] {
			continue
		}
		if k == "status" {
			statusStr, ok := v.(string)
			if !ok || !IsValidStatus(statusStr) {
				resp.ErrorCode = constants.ServerInvalidData
				c.JSON(http.StatusBadRequest, resp)
				return
			}
		}
		updateMap[k] = v
	}

	if len(updateMap) == 0 {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	updateMap["modified"] = time.Now().UnixNano() / int64(time.Millisecond)
	if err := app.studyStore.Update(Study{ID: studyID}, updateMap); err != nil {
		utils.LogError(err)
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (app *StudyAPI) UpdateStudyStatus(c *gin.Context) {
	resp := entities.NewResponse()

	studyID := c.Param(constants.ParamID)
	if studyID == "" {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	updateMap := make(map[string]interface{})
	err := c.ShouldBind(&updateMap)
	if err != nil {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	var study Study
	bytesData, _ := json.Marshal(updateMap)
	err = json.Unmarshal(bytesData, &study)
	if err != nil || !IsValidStatus(study.Status) {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	now := time.Now().UnixNano() / int64(time.Millisecond)
	updateMap["modified"] = now
	err = app.studyStore.Update(Study{ID: studyID}, updateMap)
	if err != nil {
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	c.JSON(http.StatusOK, resp)
	return
}

func (app *StudyAPI) DeleteStudy(c *gin.Context) {
	resp := entities.NewResponse()

	orthanc, err := app.orthanc(c)
	if err != nil {
		app.Logger.Warn("DeleteStudy: tenant routing failed", zap.Error(err))
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusForbidden, resp)
		return
	}

	studyID := c.Param(constants.ParamID)
	if studyID == "" {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	study, _, err := app.studyStore.Get(nil, fmt.Sprintf("_id:%s AND status.keyword:%s", studyID, constants.StudyStatusUnassigned))
	if err != nil {
		utils.LogError(err)
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	if study == nil {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	err = app.studyStore.Delete(nil, fmt.Sprintf("_id:%s AND status.keyword:%s", studyID, constants.StudyStatusUnassigned))
	if err != nil {
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	err = app.objectStore.Delete(nil, fmt.Sprintf("study_id.keyword:%s", studyID))
	if err != nil {
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	// go func() {
	// 	//delete dicom file from orthanc
	// }()
	err = orthanc.DeleteDicomFile(orthanc, *study)
	if err != nil {
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (app *StudyAPI) DeleteManyStudies(c *gin.Context) {
	resp := entities.NewResponse()

	deleteStudies := make(map[string][]string)
	err := c.ShouldBind(&deleteStudies)
	if err != nil {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	studyIDs, found := deleteStudies[constants.ParamIDs]
	if !found {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	//maximum size of list is 10, prevent risks
	if len(studyIDs) > constants.DefaultLimit {
		resp.ErrorCode = constants.ServerInvalidData
		c.JSON(http.StatusBadRequest, resp)
		return
	}

	// _, esReturn, err := app.studyStore.GetSlice(map[string][]string{
	// 	"_id": studyIDs,
	// }, fmt.Sprintf("status.keyword:%s", constants.StudyStatusUnassigned), 0, 0, "", nil)
	// deleted := esReturn.Hits.Total.Value

	// err = app.studyStore.Query(map[string][]string{"_id": studyIDs}, fmt.Sprintf("status.keyword:%s", constants.StudyStatusUnassigned), 0, 10, "", nil,
	// 	func(studies []Study, es entities.ESReturn) {
	// 		if len(studies) > 0 {
	// 			deleteStudyIDs := make([]string, 0)
	// 			for i := range studies {
	// 				deleteStudyIDs = append(deleteStudyIDs, studies[i].ID)
	// 				err := DeleteDicomFile(app.studyOrthanC, studies[i])
	// 				utils.LogError(err)
	// 			}

	// 			err = app.objectStore.Delete(map[string][]string{"study_id.keyword": deleteStudyIDs}, "")

	// 			if err != nil {
	// 				resp.ErrorCode = constants.ServerError
	// 				c.JSON(http.StatusInternalServerError, resp)
	// 				return
	// 			}
	// 		}
	// 	})

	// err = app.studyStore.Delete(map[string][]string{
	// 	"_id": studyIDs,
	// }, fmt.Sprintf("status.keyword:%s", constants.StudyStatusUnassigned))
	// if err != nil {
	// 	resp.ErrorCode = constants.ServerError
	// 	c.JSON(http.StatusInternalServerError, resp)
	// 	return
	// }

	deleted, err := DeleteStudies(studyIDs, app.studyStore, app.taskStore, app.objectStore, func() *StudyOrthanC {
		orthanc, routeErr := app.orthanc(c)
		if routeErr != nil {
			app.Logger.Warn("DeleteManyStudies: tenant routing failed", zap.Error(routeErr))
			return nil
		}
		return orthanc
	}())

	resp.Meta = &kvStr2Inf{
		"deleted":     deleted,
		"not_deleted": len(studyIDs) - deleted,
	}

	if err != nil {
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	c.JSON(http.StatusOK, resp)
}

func DeleteStudies(studyIDs []string, studyStore *StudyES, taskStore *TaskES, objectStore *object.ObjectES, studyOrthanC *StudyOrthanC) (int, error) {
	deleted := 0

	for i := range studyIDs {
		studyID := studyIDs[i]

		// Fetch study by ID regardless of status — admin can delete any study.
		s, _, err := studyStore.Get(nil, fmt.Sprintf("_id:%s", studyID))
		if err != nil {
			utils.LogError(err)
			continue
		}
		if s == nil {
			continue
		}

		// Cascade-delete associated tasks (covers ASSIGNED / COMPLETED studies).
		// Non-fatal: log and continue so the study itself is still removed.
		if err = taskStore.Delete(nil, fmt.Sprintf("study_id.keyword:%s", studyID)); err != nil {
			utils.LogError(err)
		}

		err = objectStore.Delete(nil, fmt.Sprintf("study_id.keyword:%s", studyID))
		if err != nil {
			return deleted, err
		}

		err = studyStore.Delete(nil, fmt.Sprintf("_id:%s", studyID))
		if err != nil {
			return deleted, err
		}

		// Non-fatal: Orthanc may not have this study if already removed externally.
		err = studyOrthanC.DeleteDicomFile(studyOrthanC, *s)
		if err != nil {
			utils.LogError(err)
		}

		deleted++
	}

	return deleted, nil
}

// BackfillAssignments is the WL-3 one-shot migration endpoint.  It reads
// every study currently in Orthanc, fetches the assignment metadata at
// key 1025 if present, and upserts the equivalent record into the ES
// assignment store.
//
// Idempotent: re-running it overwrites ES rows from current Orthanc
// state, which is exactly what we want if Orthanc has drifted ahead
// (e.g. an earlier dual-write failed silently).
//
// Returns counts so an operator can verify totals match Orthanc's view
// before the WL-4 cutover flips reads to ES.
func (app *StudyAPI) BackfillAssignments(c *gin.Context) {
	resp := entities.NewResponse()

	orthanc, err := app.orthanc(c)
	if err != nil {
		app.Logger.Warn("BackfillAssignments: tenant routing failed", zap.Error(err))
		resp.ErrorCode = constants.ServerFailed
		c.JSON(http.StatusForbidden, resp)
		return
	}

	if app.assignmentStore == nil {
		resp.ErrorCode = constants.ServerError
		resp.Data = kvStr2Inf{"error": "assignment store not configured"}
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	app.Logger.Info("Backfill: starting one-shot ES assignment migration")
	startedAt := time.Now()

	allStudies, err := orthanc.GetAllStudies()
	if err != nil {
		app.Logger.Error("Backfill: failed to list studies from Orthanc", zap.Error(err))
		resp.ErrorCode = constants.ServerError
		c.JSON(http.StatusInternalServerError, resp)
		return
	}

	var (
		scanned   int
		backfilled int
		skipped   int
		errored   int
	)

	for _, s := range allStudies {
		scanned++

		mainTags, _ := s["MainDicomTags"].(map[string]interface{})
		if mainTags == nil {
			skipped++
			continue
		}
		studyUID, _ := mainTags["StudyInstanceUID"].(string)
		if studyUID == "" {
			skipped++
			continue
		}

		normalizedUID := normalizeStudyInstanceUID(studyUID)
		existing, err := orthanc.GetStudyAssignment(normalizedUID)
		if err != nil {
			// Treat lookup error as "no assignment" — backfill is
			// best-effort and missing data here just means we have
			// nothing to mirror for this study.
			app.Logger.Debug("Backfill: lookup failed, skipping",
				zap.String("normalized_uid", normalizedUID),
				zap.Error(err),
			)
			skipped++
			continue
		}
		if existing == nil || existing.AssigneeID == "" {
			skipped++
			continue
		}

		assignedAt := existing.AssignedAt
		if assignedAt == "" {
			assignedAt = time.Now().UTC().Format(time.RFC3339)
		}

		if err := app.assignmentStore.Set(Assignment{
			StudyInstanceUID: normalizedUID,
			AssigneeID:       existing.AssigneeID,
			AssignedAt:       assignedAt,
			Priority:         existing.Priority,
			Notes:            existing.Notes,
		}); err != nil {
			app.Logger.Warn("Backfill: ES write failed",
				zap.String("normalized_uid", normalizedUID),
				zap.Error(err),
			)
			errored++
			continue
		}

		backfilled++
	}

	took := time.Since(startedAt)
	app.Logger.Info("Backfill: complete",
		zap.Int("scanned", scanned),
		zap.Int("backfilled", backfilled),
		zap.Int("skipped", skipped),
		zap.Int("errored", errored),
		zap.Duration("took", took),
	)

	resp.Data = kvStr2Inf{
		"scanned":    scanned,
		"backfilled": backfilled,
		"skipped":    skipped,
		"errored":    errored,
		"took_ms":    took.Milliseconds(),
	}
	c.JSON(http.StatusOK, resp)
}

package study

import "encoding/json"

// Assignment is a workflow record indicating that a given study has been
// assigned to a radiologist for review.  It is stored in a dedicated
// Elasticsearch index (`vinlab_study_assignments`) so that the worklist
// endpoint can answer "which studies are assigned to user X" with a single
// indexed query rather than scanning every study in Orthanc.
//
// During the WL-2 dual-write phase, this record is written *in addition to*
// (not instead of) the existing Orthanc per-study metadata at key 1025.
// Orthanc remains the source of truth until WL-4 cuts reads over to ES.
//
// The document ID in Elasticsearch is the normalized StudyInstanceUID — i.e.
// the canonical UID with any VinLab project-UUID prefix stripped.  Using the
// UID as the document ID makes upserts atomic (one assignment per study) and
// matches the invariant the existing Orthanc-metadata storage already
// enforces.
type Assignment struct {
	StudyInstanceUID string `json:"study_instance_uid"`
	AssigneeID       string `json:"assignee_id"`
	AssigneeUsername string `json:"assignee_username,omitempty"`
	AssignedBy       string `json:"assigned_by,omitempty"`
	AssignedAt       string `json:"assigned_at"` // RFC 3339
	Priority         string `json:"priority,omitempty"`
	Notes            string `json:"notes,omitempty"`

	// HospitalID and ProjectID are reserved for future tenant-scoped queries
	// (Phase 9 multi-hospital silo).  They are intentionally part of the
	// schema now so that the index template does not need to be re-applied
	// later — populating them is a separate change.
	HospitalID string `json:"hospital_id,omitempty"`
	ProjectID  string `json:"project_id,omitempty"`

	// Active is the soft-delete flag.  Unassign sets this to false rather
	// than deleting the document, so we keep an audit trail of who was
	// previously assigned to a study.
	Active   bool  `json:"active"`
	Created  int64 `json:"created"`  // ms since epoch
	Modified int64 `json:"modified"` // ms since epoch
}

func (a *Assignment) String() string {
	b, _ := json.Marshal(a)
	return string(b)
}

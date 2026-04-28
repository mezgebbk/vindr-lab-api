package stats

import (
	"encoding/json"
	"time"
	"vindr-lab-api/constants"

	"github.com/google/uuid"
)

type LabelExport struct {
	ID        string   `json:"id"`
	Created   int64    `json:"created"`
	FilePath  string   `json:"file_path"`
	CreatorID string   `json:"creator_id"`
	ProjectID string   `json:"project_id"`
	Tag       string   `json:"tag"`
	LabelIDs  []string `json:"label_ids"`
	Status    string   `json:"status"`
	/* Format of the exported archive.  "json" (default) produces the raw
	 * single-JSON dump that has always shipped; "coco" produces an ML-ready
	 * zip (DICOMs rendered as PNG + COCO annotations + raw JSON + manifest)
	 * built by the uploader service. */
	Format string `json:"format"`
}

func (labelExport *LabelExport) String() string {
	b, _ := json.Marshal(labelExport)
	return string(b)
}

func (labelExport *LabelExport) New() {
	labelExport.ID = uuid.New().String()
	labelExport.Created = time.Now().UnixNano() / int64(time.Millisecond)
	if labelExport.Format == "" {
		labelExport.Format = "json"
	}
	/* File extension mirrors the artefact type: .json for the raw dump,
	 * .zip for the COCO bundle.  The MinIO object is stored under the
	 * bare tag; FilePath only governs Content-Disposition at download. */
	if labelExport.Format == "coco" {
		labelExport.FilePath = labelExport.Tag + ".zip"
	} else {
		labelExport.FilePath = labelExport.Tag + ".json"
	}
	labelExport.Status = constants.ExportStatusPending
}

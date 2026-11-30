package api

import (
	"context"
	"net/http"
	"strings"

	"taskmaster/internal/models"
	"taskmaster/internal/utils"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// ListStatusTags returns pipeline status columns ordered by sort_order.
// When ?project_id= is provided, returns global defaults plus that project's custom statuses.
func (s *Server) ListStatusTags(w http.ResponseWriter, r *http.Request) {
	tags := make([]models.StatusTag, 0)
	q := s.DB.NewSelect().Model(&tags)

	if projectID := strings.TrimSpace(r.URL.Query().Get("project_id")); projectID != "" {
		q = q.Where("(project_id IS NULL OR project_id = ?)", projectID)
	} else {
		q = q.Where("project_id IS NULL")
	}

	if err := q.Order("sort_order ASC", "name ASC").Scan(r.Context()); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to query status tags")
		return
	}

	utils.WriteJSON(w, http.StatusOK, tags)
}

// CreateStatusTag creates a custom status tag (optionally scoped to a project and inserted after an existing tag).
func (s *Server) CreateStatusTag(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProjectID     *string `json:"project_id"`
		Name          string  `json:"name"`
		Color         string  `json:"color"`
		AfterStatusID string  `json:"after_status_id"`
	}
	if err := utils.DecodeJSON(r, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		utils.WriteError(w, http.StatusBadRequest, "status tag name is required")
		return
	}

	name := strings.TrimSpace(req.Name)
	var projectID *string
	if req.ProjectID != nil {
		if trimmed := strings.TrimSpace(*req.ProjectID); trimmed != "" {
			exists, err := s.DB.NewSelect().Model((*models.Project)(nil)).Where("id = ?", trimmed).Exists(r.Context())
			if err != nil || !exists {
				utils.WriteError(w, http.StatusBadRequest, "invalid project_id")
				return
			}
			projectID = &trimmed
		}
	}

	// Prevent duplicate name among defaults or within the same project
	dupQuery := s.DB.NewSelect().Model((*models.StatusTag)(nil)).Where("LOWER(name) = LOWER(?)", name)
	if projectID != nil {
		dupQuery = dupQuery.Where("(project_id IS NULL OR project_id = ?)", *projectID)
	} else {
		dupQuery = dupQuery.Where("project_id IS NULL")
	}
	if dup, err := dupQuery.Exists(r.Context()); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to validate status tag")
		return
	} else if dup {
		utils.WriteError(w, http.StatusConflict, "status tag already exists")
		return
	}

	// Load current ordered tags for this scope to compute clean sort_order placement
	existing := make([]models.StatusTag, 0)
	listQ := s.DB.NewSelect().Model(&existing)
	if projectID != nil {
		listQ = listQ.Where("(project_id IS NULL OR project_id = ?)", *projectID)
	} else {
		listQ = listQ.Where("project_id IS NULL")
	}
	if err := listQ.Order("sort_order ASC", "name ASC").Scan(r.Context()); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to load status tags")
		return
	}

	color := strings.TrimSpace(req.Color)
	if color == "" {
		color = "#38bdf8"
	}

	tag := models.StatusTag{
		ID:        uuid.New().String(),
		ProjectID: projectID,
		Name:      name,
		Color:     color,
		IsSystem:  false,
	}

	// Determine insertion index: after req.AfterStatusID, or before Done if not specified
	insertIdx := len(existing)
	if req.AfterStatusID != "" {
		for i, t := range existing {
			if t.ID == req.AfterStatusID {
				insertIdx = i + 1
				break
			}
		}
	} else {
		for i, t := range existing {
			if t.Name == "Done" {
				insertIdx = i
				break
			}
		}
	}

	err := s.DB.RunInTx(r.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		ordered := make([]models.StatusTag, 0, len(existing)+1)
		ordered = append(ordered, existing[:insertIdx]...)
		ordered = append(ordered, tag)
		ordered = append(ordered, existing[insertIdx:]...)

		for i := range ordered {
			ordered[i].SortOrder = (i + 1) * 100
			if ordered[i].ID == tag.ID {
				tag.SortOrder = ordered[i].SortOrder
				if _, err := tx.NewInsert().Model(&tag).Exec(ctx); err != nil {
					return err
				}
			} else {
				if _, err := tx.NewUpdate().
					Model((*models.StatusTag)(nil)).
					Set("sort_order = ?", ordered[i].SortOrder).
					Where("id = ?", ordered[i].ID).
					Exec(ctx); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to create status tag: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusCreated, tag)
}

// ReorderStatusTags updates sort_order for the provided ordered list of status tag IDs.
func (s *Server) ReorderStatusTags(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrderedIDs []string `json:"ordered_ids"`
	}
	if err := utils.DecodeJSON(r, &req); err != nil || len(req.OrderedIDs) == 0 {
		utils.WriteError(w, http.StatusBadRequest, "ordered_ids is required")
		return
	}

	err := s.DB.RunInTx(r.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		for i, id := range req.OrderedIDs {
			if _, err := tx.NewUpdate().
				Model((*models.StatusTag)(nil)).
				Set("sort_order = ?", (i+1)*100).
				Where("id = ?", id).
				Exec(ctx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to reorder status tags: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "status tags reordered"})
}

// DeleteStatusTag removes a custom (non-system) status tag if no tasks are assigned to it.
func (s *Server) DeleteStatusTag(w http.ResponseWriter, r *http.Request) {
	id, err := utils.RequirePathID(r, "id", "status tag id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var tag models.StatusTag
	if err := s.DB.NewSelect().Model(&tag).Where("id = ?", id).Scan(r.Context()); err != nil {
		if utils.IsNotFound(err) {
			utils.WriteError(w, http.StatusNotFound, "status tag not found")
			return
		}
		utils.WriteError(w, http.StatusInternalServerError, "failed to query status tag")
		return
	}

	if tag.IsSystem {
		utils.WriteError(w, http.StatusBadRequest, "default system status tags cannot be removed")
		return
	}

	inUse, err := s.DB.NewSelect().
		Model((*models.Task)(nil)).
		Where("status_id = ?", id).
		Exists(r.Context())
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to check tasks for status tag")
		return
	}
	if inUse {
		utils.WriteError(w, http.StatusBadRequest, "cannot delete status tag while tasks are in this status")
		return
	}

	if _, err := utils.DeleteByID(r.Context(), s.DB.DB, (*models.StatusTag)(nil), id); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to delete status tag")
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "status tag deleted"})
}

// ListPriorities returns the available priority options
func (s *Server) ListPriorities(w http.ResponseWriter, r *http.Request) {
	priorities := []models.Priority{
		models.PriorityLow,
		models.PriorityMedium,
		models.PriorityHigh,
		models.PriorityUrgent,
	}
	utils.WriteJSON(w, http.StatusOK, priorities)
}

// ListTypeTags returns the available task type tag enum options
func (s *Server) ListTypeTags(w http.ResponseWriter, r *http.Request) {
	typeTags := []models.TaskType{
		models.TaskTypeTask,
		models.TaskTypeBug,
		models.TaskTypeFeature,
		models.TaskTypeOptimise,
	}
	utils.WriteJSON(w, http.StatusOK, typeTags)
}

// ListLabels returns all custom user-defined labels ordered by name
func (s *Server) ListLabels(w http.ResponseWriter, r *http.Request) {
	labels := make([]models.Label, 0)
	err := s.DB.NewSelect().
		Model(&labels).
		Order("name ASC").
		Scan(r.Context())
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to query labels")
		return
	}

	utils.WriteJSON(w, http.StatusOK, labels)
}

// CreateLabel creates a new custom label
func (s *Server) CreateLabel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	}
	if err := utils.DecodeJSON(r, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		utils.WriteError(w, http.StatusBadRequest, "label name is required")
		return
	}

	name := strings.TrimSpace(req.Name)
	color := strings.TrimSpace(req.Color)
	if color == "" {
		color = "#38bdf8"
	}

	exists, err := s.DB.NewSelect().
		Model((*models.Label)(nil)).
		Where("LOWER(name) = LOWER(?)", name).
		Exists(r.Context())
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to check label")
		return
	}
	if exists {
		utils.WriteError(w, http.StatusConflict, "label already exists")
		return
	}

	label := models.Label{
		ID:    uuid.New().String(),
		Name:  name,
		Color: color,
	}
	if _, err := s.DB.NewInsert().Model(&label).Exec(r.Context()); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to create label")
		return
	}

	utils.WriteJSON(w, http.StatusCreated, label)
}

// DeleteLabel removes a custom label (tasks referencing it will have label_id set to NULL)
func (s *Server) DeleteLabel(w http.ResponseWriter, r *http.Request) {
	id, err := utils.RequirePathID(r, "id", "label id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	deleted, err := utils.DeleteByID(r.Context(), s.DB.DB, (*models.Label)(nil), id)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to delete label")
		return
	}
	if !deleted {
		utils.WriteError(w, http.StatusNotFound, "label not found")
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "label deleted"})
}

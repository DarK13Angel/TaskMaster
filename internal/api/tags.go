package api

import (
	"net/http"
	"strings"

	"taskmaster/internal/models"
	"taskmaster/internal/utils"

	"github.com/google/uuid"
)

// ListStatusTags returns all pipeline status columns ordered by sort_order
func (s *Server) ListStatusTags(w http.ResponseWriter, r *http.Request) {
	tags := make([]models.StatusTag, 0)
	err := s.DB.NewSelect().
		Model(&tags).
		Order("sort_order ASC").
		Scan(r.Context())
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to query status tags")
		return
	}

	utils.WriteJSON(w, http.StatusOK, tags)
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

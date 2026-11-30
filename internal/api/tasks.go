package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"taskmaster/internal/models"
	"taskmaster/internal/state"
	"taskmaster/internal/utils"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

func (s *Server) taskBaseSelect(model any) *bun.SelectQuery {
	return s.DB.NewSelect().
		Model(model).
		Column("t.id", "t.project_id", "t.parent_task", "t.title", "t.notes", "t.status_id", "t.priority", "t.due_date", "t.created_at", "t.updated_at", "t.completed_at").
		ColumnExpr("p.name AS project_name").
		ColumnExpr("s.name AS status_name").
		ColumnExpr("COALESCE(l.name, '') AS label_name").
		ColumnExpr("COALESCE(l.color, '') AS label_color").
		Join("JOIN projects p ON t.project_id = p.id").
		Join("JOIN status_tags s ON t.status_id = s.id").
		Join("LEFT JOIN labels l ON t.label_id = l.id")
}

func (s *Server) validateLabelID(ctx context.Context, labelID string) error {
	exists, err := s.DB.NewSelect().
		Model((*models.Label)(nil)).
		Where("id = ?", labelID).
		Exists(ctx)
	if err != nil {
		return errors.New("failed to validate label_id")
	}
	if !exists {
		return errors.New("invalid label_id")
	}
	return nil
}

func (s *Server) validateParentTask(ctx context.Context, parentID, projectID, selfTaskID string) error {
	if selfTaskID != "" && parentID == selfTaskID {
		return errors.New("task cannot be its own parent")
	}

	var parentProjectID string
	if err := s.DB.NewSelect().
		Model((*models.Task)(nil)).
		Column("project_id").
		Where("id = ?", parentID).
		Scan(ctx, &parentProjectID); err != nil {
		return errors.New("invalid parent_task")
	}
	if parentProjectID != projectID {
		return errors.New("parent_task must belong to the same project")
	}
	return nil
}

// ListTasks returns tasks with optional query filters and subtask counts
func (s *Server) ListTasks(w http.ResponseWriter, r *http.Request) {
	tasks := make([]models.Task, 0)
	q := s.taskBaseSelect(&tasks).
		ColumnExpr("(SELECT COUNT(*) FROM subtasks WHERE task_id = t.id) AS total_subtasks").
		ColumnExpr("(SELECT COUNT(*) FROM subtasks WHERE task_id = t.id AND is_done = 1) AS done_subtasks")

	if r.URL.Query().Get("include_archived") != "true" {
		q = q.Where("COALESCE(p.is_archived, 0) = 0")
	}
	if projectID := r.URL.Query().Get("project_id"); projectID != "" {
		q = q.Where("t.project_id = ?", projectID)
	}
	if statusID := r.URL.Query().Get("status_id"); statusID != "" {
		q = q.Where("t.status_id = ?", statusID)
	}
	if priority := r.URL.Query().Get("priority"); priority != "" {
		q = q.Where("t.priority = ?", priority)
	}
	if typeTag := r.URL.Query().Get("type_tag"); typeTag != "" {
		q = q.Where("t.type_tag = ?", typeTag)
	}
	if labelID := r.URL.Query().Get("label_id"); labelID != "" {
		q = q.Where("t.label_id = ?", labelID)
	}
	if search := r.URL.Query().Get("search"); search != "" {
		pattern := "%" + search + "%"
		q = q.Where("(t.title LIKE ? OR t.notes LIKE ?)", pattern, pattern)
	}

	if err := q.Order("t.created_at DESC").Scan(r.Context()); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to query tasks: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusOK, tasks)
}

// GetTask returns a single task with its full list of subtasks and child tasks
func (s *Server) GetTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := utils.RequirePathID(r, "id", "task id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var t models.Task
	err = s.taskBaseSelect(&t).
		Relation("Subtasks", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Order("sort_order ASC", "created_at ASC")
		}).
		Relation("ChildTasks", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Order("created_at ASC")
		}).
		Where("t.id = ?", taskID).
		Scan(r.Context())
	if err != nil {
		if utils.IsNotFound(err) {
			utils.WriteError(w, http.StatusNotFound, "task not found")
			return
		}
		utils.WriteError(w, http.StatusInternalServerError, "failed to fetch task: "+err.Error())
		return
	}

	for _, st := range t.Subtasks {
		t.TotalSubtasks++
		if st.IsDone {
			t.DoneSubtasks++
		}
	}

	utils.WriteJSON(w, http.StatusOK, t)
}

// CreateTask adds a new task to a project
func (s *Server) CreateTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProjectID  string          `json:"project_id"`
		ParentTask *string         `json:"parent_task"`
		Title      string          `json:"title"`
		Notes      string          `json:"notes"`
		StatusID   string          `json:"status_id"`
		TypeTag    models.TaskType `json:"type_tag"`
		LabelID    *string         `json:"label_id"`
		Priority   models.Priority `json:"priority"`
		DueDate    *time.Time      `json:"due_date"`
	}

	if err := utils.DecodeJSON(r, &req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		utils.WriteError(w, http.StatusBadRequest, "task title is required")
		return
	}

	// Default to first project if project_id not provided
	if req.ProjectID == "" {
		err := s.DB.NewSelect().
			Model((*models.Project)(nil)).
			Column("id").
			Order("sort_order ASC").
			Limit(1).
			Scan(r.Context(), &req.ProjectID)
		if err != nil {
			utils.WriteError(w, http.StatusBadRequest, "no project found; create a project first")
			return
		}
	}

	// Fetch or default the status_id to an initial status (ToDo or Backlog)
	var targetStatus models.StatusTag
	if req.StatusID != "" {
		if err := s.DB.NewSelect().Model(&targetStatus).Where("id = ?", req.StatusID).Scan(r.Context()); err != nil {
			utils.WriteError(w, http.StatusBadRequest, "invalid status_id")
			return
		}
	} else {
		if err := s.DB.NewSelect().Model(&targetStatus).Where("name = ?", "ToDo").Scan(r.Context()); err != nil {
			utils.WriteError(w, http.StatusInternalServerError, "default ToDo status not found")
			return
		}
	}

	if err := state.ValidateCreation(targetStatus); err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var parentTask *string
	if req.ParentTask != nil {
		if trimmed := strings.TrimSpace(*req.ParentTask); trimmed != "" {
			if err := s.validateParentTask(r.Context(), trimmed, req.ProjectID, ""); err != nil {
				utils.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			parentTask = &trimmed
		}
	}

	var labelID *string
	if req.LabelID != nil {
		if trimmed := strings.TrimSpace(*req.LabelID); trimmed != "" {
			if err := s.validateLabelID(r.Context(), trimmed); err != nil {
				utils.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			labelID = &trimmed
		}
	}

	if !req.TypeTag.IsValid() {
		req.TypeTag = models.TaskTypeTask
	}

	if !req.Priority.IsValid() {
		req.Priority = models.PriorityMedium
	}

	id := uuid.New().String()
	task := models.Task{
		ID:         id,
		ProjectID:  req.ProjectID,
		ParentTask: parentTask,
		Title:      req.Title,
		Notes:      req.Notes,
		StatusID:   targetStatus.ID,
		TypeTag:    req.TypeTag,
		LabelID:    labelID,
		Priority:   req.Priority,
		DueDate:    req.DueDate,
	}

	if _, err := s.DB.NewInsert().Model(&task).Exec(r.Context()); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to insert task: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusCreated, map[string]string{
		"id":        id,
		"title":     req.Title,
		"status_id": targetStatus.ID,
		"type_tag":  string(req.TypeTag),
		"priority":  string(req.Priority),
	})
}

// UpdateTask edits the task content (title, notes, priority, due_date, project_id, parent_task)
func (s *Server) UpdateTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := utils.RequirePathID(r, "id", "task id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var req struct {
		Title      *string          `json:"title"`
		Notes      *string          `json:"notes"`
		TypeTag    *models.TaskType `json:"type_tag"`
		LabelID    *string          `json:"label_id"`
		Priority   *models.Priority `json:"priority"`
		DueDate    *time.Time       `json:"due_date"`
		ProjectID  *string          `json:"project_id"`
		ParentTask *string          `json:"parent_task"`
	}
	if err := utils.DecodeJSON(r, &req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	q := s.DB.NewUpdate().Model((*models.Task)(nil))
	hasUpdates := false

	if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
		q = q.Set("title = ?", strings.TrimSpace(*req.Title))
		hasUpdates = true
	}
	if req.Notes != nil {
		q = q.Set("notes = ?", strings.TrimSpace(*req.Notes))
		hasUpdates = true
	}
	if req.Priority != nil && req.Priority.IsValid() {
		q = q.Set("priority = ?", *req.Priority)
		hasUpdates = true
	}
	if req.TypeTag != nil && req.TypeTag.IsValid() {
		q = q.Set("type_tag = ?", *req.TypeTag)
		hasUpdates = true
	}
	if req.LabelID != nil {
		trimmed := strings.TrimSpace(*req.LabelID)
		if trimmed == "" {
			q = q.Set("label_id = NULL")
		} else {
			if err := s.validateLabelID(r.Context(), trimmed); err != nil {
				utils.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			q = q.Set("label_id = ?", trimmed)
		}
		hasUpdates = true
	}
	if req.DueDate != nil {
		q = q.Set("due_date = ?", *req.DueDate)
		hasUpdates = true
	}
	if req.ProjectID != nil && *req.ProjectID != "" {
		q = q.Set("project_id = ?", *req.ProjectID)
		hasUpdates = true
	}
	if req.ParentTask != nil {
		trimmed := strings.TrimSpace(*req.ParentTask)
		if trimmed == "" {
			q = q.Set("parent_task = NULL")
			hasUpdates = true
		} else {
			targetProjectID := ""
			if req.ProjectID != nil && *req.ProjectID != "" {
				targetProjectID = *req.ProjectID
			} else if err := s.DB.NewSelect().
				Model((*models.Task)(nil)).
				Column("project_id").
				Where("id = ?", taskID).
				Scan(r.Context(), &targetProjectID); err != nil {
				utils.WriteError(w, http.StatusNotFound, "task not found")
				return
			}
			if err := s.validateParentTask(r.Context(), trimmed, targetProjectID, taskID); err != nil {
				utils.WriteError(w, http.StatusBadRequest, err.Error())
				return
			}
			q = q.Set("parent_task = ?", trimmed)
			hasUpdates = true
		}
	}

	if !hasUpdates {
		utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "no changes"})
		return
	}

	res, err := q.Set("updated_at = CURRENT_TIMESTAMP").Where("id = ?", taskID).Exec(r.Context())
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to update task: "+err.Error())
		return
	}
	if !utils.HasRowsAffected(res) {
		utils.WriteError(w, http.StatusNotFound, "task not found")
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "task updated successfully"})
}

// MoveTask transitions a task to a target status after running state machine validation
func (s *Server) MoveTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := utils.RequirePathID(r, "id", "task id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var req models.MoveTaskRequest
	if err := utils.DecodeJSON(r, &req); err != nil || req.TargetStatusID == "" {
		utils.WriteError(w, http.StatusBadRequest, "target_status_id is required")
		return
	}

	// 1. Fetch current task status
	var currentStatus models.StatusTag
	err = s.DB.NewSelect().
		Model(&currentStatus).
		Join("JOIN tasks t ON t.status_id = st.id").
		Where("t.id = ?", taskID).
		Scan(r.Context())
	if err != nil {
		if utils.IsNotFound(err) {
			utils.WriteError(w, http.StatusNotFound, "task not found")
			return
		}
		utils.WriteError(w, http.StatusInternalServerError, "failed to fetch task: "+err.Error())
		return
	}

	if currentStatus.ID == req.TargetStatusID {
		utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "status unchanged"})
		return
	}

	// 2. Fetch target status
	var targetStatus models.StatusTag
	if err := s.DB.NewSelect().Model(&targetStatus).Where("id = ?", req.TargetStatusID).Scan(r.Context()); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "target status not found")
		return
	}

	// 3. Validate transition
	if err := state.ValidateTransition(currentStatus, targetStatus); err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 4. Update task status & timestamp (record completed_at if moving to Done or Killed)
	var completedAt *time.Time
	if targetStatus.Name == "Done" || targetStatus.Name == "Killed" {
		now := time.Now().UTC()
		completedAt = &now
	}

	_, err = s.DB.NewUpdate().
		Model((*models.Task)(nil)).
		Set("status_id = ?", targetStatus.ID).
		Set("completed_at = ?", completedAt).
		Set("updated_at = CURRENT_TIMESTAMP").
		Where("id = ?", taskID).
		Exec(r.Context())
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to update task: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{
		"id":              taskID,
		"new_status_id":   targetStatus.ID,
		"new_status_name": targetStatus.Name,
	})
}

// DeleteTask removes a task
func (s *Server) DeleteTask(w http.ResponseWriter, r *http.Request) {
	taskID, err := utils.RequirePathID(r, "id", "task id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	deleted, err := utils.DeleteByID(r.Context(), s.DB.DB, (*models.Task)(nil), taskID)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to delete task")
		return
	}
	if !deleted {
		utils.WriteError(w, http.StatusNotFound, "task not found")
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "task deleted"})
}

// ==========================================
// SUBTASKS (CHECKLIST) HANDLERS
// ==========================================

// ListSubtasks returns all subtasks for a given task
func (s *Server) ListSubtasks(w http.ResponseWriter, r *http.Request) {
	taskID, err := utils.RequirePathID(r, "id", "task id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	subtasks := make([]models.Subtask, 0)
	err = s.DB.NewSelect().
		Model(&subtasks).
		Where("task_id = ?", taskID).
		Order("sort_order ASC", "created_at ASC").
		Scan(r.Context())
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to query subtasks")
		return
	}

	utils.WriteJSON(w, http.StatusOK, subtasks)
}

// AddSubtask creates a new checklist item under a task
func (s *Server) AddSubtask(w http.ResponseWriter, r *http.Request) {
	taskID, err := utils.RequirePathID(r, "id", "task id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var req struct {
		Title string `json:"title"`
	}
	if err := utils.DecodeJSON(r, &req); err != nil || strings.TrimSpace(req.Title) == "" {
		utils.WriteError(w, http.StatusBadRequest, "subtask title is required")
		return
	}

	sortOrder, err := utils.NextSortOrder(r.Context(), s.DB.DB, (*models.Subtask)(nil), "task_id = ?", taskID)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to add subtask: "+err.Error())
		return
	}

	id := uuid.New().String()
	st := models.Subtask{
		ID:        id,
		TaskID:    taskID,
		Title:     strings.TrimSpace(req.Title),
		IsDone:    false,
		SortOrder: sortOrder,
	}

	if _, err := s.DB.NewInsert().Model(&st).Exec(r.Context()); err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to add subtask: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusCreated, models.Subtask{
		ID:     id,
		TaskID: taskID,
		Title:  req.Title,
		IsDone: false,
	})
}

// ToggleSubtask toggles completion or updates title of a subtask
func (s *Server) ToggleSubtask(w http.ResponseWriter, r *http.Request) {
	subtaskID, err := utils.RequirePathID(r, "id", "subtask id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	var req struct {
		Title  *string `json:"title"`
		IsDone *bool   `json:"is_done"`
	}
	if err := utils.DecodeJSON(r, &req); err != nil {
		utils.WriteError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	q := s.DB.NewUpdate().Model((*models.Subtask)(nil))
	hasUpdates := false

	if req.Title != nil {
		q = q.Set("title = ?", strings.TrimSpace(*req.Title))
		hasUpdates = true
	}
	if req.IsDone != nil {
		q = q.Set("is_done = ?", *req.IsDone)
		hasUpdates = true
	}

	if !hasUpdates {
		utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "no changes"})
		return
	}

	res, err := q.Where("id = ?", subtaskID).Exec(r.Context())
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to update subtask: "+err.Error())
		return
	}
	if !utils.HasRowsAffected(res) {
		utils.WriteError(w, http.StatusNotFound, "subtask not found")
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "subtask updated"})
}

// DeleteSubtask removes a checklist item
func (s *Server) DeleteSubtask(w http.ResponseWriter, r *http.Request) {
	subtaskID, err := utils.RequirePathID(r, "id", "subtask id")
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	deleted, err := utils.DeleteByID(r.Context(), s.DB.DB, (*models.Subtask)(nil), subtaskID)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "failed to delete subtask")
		return
	}
	if !deleted {
		utils.WriteError(w, http.StatusNotFound, "subtask not found")
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]string{"message": "subtask deleted"})
}

package api

import (
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"taskmaster/internal/cleanup"
	"taskmaster/internal/db"
	"taskmaster/internal/utils"
)

type Server struct {
	DB     *db.DB
	DistFS fs.FS
}

func NewServer(database *db.DB, distFS fs.FS) *Server {
	return &Server{DB: database, DistFS: distFS}
}

// enableCors allows local Vue FE to talk to API without CORS issues
func enableCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slog.Default().Enabled(r.Context(), slog.LevelDebug) {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		slog.Debug("http request",
			"method", r.Method,
			"path", r.URL.RequestURI(),
			"status", rec.status,
			"duration", time.Since(start).String(),
		)
	})
}

// Routes registers all API endpoints and applies CORS and debug logging middleware
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	// Health check
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		utils.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok", "app": "TaskMaster"})
	})

	// Status Tags, Type Tags, Labels & Priorities
	mux.HandleFunc("GET /api/v1/status-tags", s.ListStatusTags)
	mux.HandleFunc("GET /api/v1/type-tags", s.ListTypeTags)
	mux.HandleFunc("GET /api/v1/labels", s.ListLabels)
	mux.HandleFunc("POST /api/v1/labels", s.CreateLabel)
	mux.HandleFunc("DELETE /api/v1/labels/{id}", s.DeleteLabel)
	mux.HandleFunc("POST /api/v1/status-tags", s.CreateStatusTag)
	mux.HandleFunc("PUT /api/v1/status-tags/reorder", s.ReorderStatusTags)
	mux.HandleFunc("DELETE /api/v1/status-tags/{id}", s.DeleteStatusTag)
	mux.HandleFunc("GET /api/v1/type-tags", s.ListTypeTags)
	mux.HandleFunc("GET /api/v1/labels", s.ListLabels)
	mux.HandleFunc("POST /api/v1/labels", s.CreateLabel)
	mux.HandleFunc("DELETE /api/v1/labels/{id}", s.DeleteLabel)
	mux.HandleFunc("GET /api/v1/priorities", s.ListPriorities)

	// Projects
	mux.HandleFunc("GET /api/v1/projects", s.ListProjects)
	mux.HandleFunc("GET /api/v1/projects/{id}", s.GetProject)
	mux.HandleFunc("POST /api/v1/projects", s.CreateProject)
	mux.HandleFunc("PATCH /api/v1/projects/{id}", s.UpdateProject)
	mux.HandleFunc("DELETE /api/v1/projects/{id}", s.DeleteProject)

	// Tasks
	mux.HandleFunc("GET /api/v1/tasks", s.ListTasks)
	mux.HandleFunc("GET /api/v1/tasks/{id}", s.GetTask)
	mux.HandleFunc("POST /api/v1/tasks", s.CreateTask)
	mux.HandleFunc("PATCH /api/v1/tasks/{id}", s.UpdateTask)
	mux.HandleFunc("POST /api/v1/tasks/{id}/move", s.MoveTask)
	mux.HandleFunc("DELETE /api/v1/tasks/{id}", s.DeleteTask)

	// Subtasks (Checklist)
	mux.HandleFunc("GET /api/v1/tasks/{id}/subtasks", s.ListSubtasks)
	mux.HandleFunc("POST /api/v1/tasks/{id}/subtasks", s.AddSubtask)
	mux.HandleFunc("PATCH /api/v1/subtasks/{id}", s.ToggleSubtask)
	mux.HandleFunc("DELETE /api/v1/subtasks/{id}", s.DeleteSubtask)

	// System & Maintenance
	mux.HandleFunc("POST /api/v1/system/cleanup", s.TriggerCleanup)

	// Embedded / Static SPA Web UI
	if s.DistFS != nil {
		fileServer := http.FileServer(http.FS(s.DistFS))
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.NotFound(w, r)
				return
			}

			filePath := strings.TrimPrefix(r.URL.Path, "/")
			if filePath != "" {
				if f, err := s.DistFS.Open(filePath); err == nil {
					f.Close()
					fileServer.ServeHTTP(w, r)
					return
				}
			}

			// SPA Fallback for client-side routing
			r.URL.Path = "/"
			fileServer.ServeHTTP(w, r)
		})
	}

	return logRequests(enableCORS(mux))
}

// TriggerCleanup manually runs the purge routine with an optional ?days= query param (defaults to 30)
func (s *Server) TriggerCleanup(w http.ResponseWriter, r *http.Request) {
	days := 30
	if daysStr := r.URL.Query().Get("days"); daysStr != "" {
		if parsed, err := strconv.Atoi(daysStr); err == nil && parsed > 0 {
			days = parsed
		}
	}

	deleted, err := cleanup.PurgeOldCompletedTasks(s.DB, days)
	if err != nil {
		utils.WriteError(w, http.StatusInternalServerError, "cleanup failed: "+err.Error())
		return
	}

	utils.WriteJSON(w, http.StatusOK, map[string]any{
		"message":        "cleanup complete",
		"purged_count":   deleted,
		"retention_days": days,
	})
}

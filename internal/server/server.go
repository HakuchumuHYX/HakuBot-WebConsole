package server

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hakubot-webconsole/internal/autochat"
	"hakubot-webconsole/internal/query"
	"hakubot-webconsole/internal/storage"
	"hakubot-webconsole/internal/sysmonitor"
)

type Server struct {
	repository   *query.Repository
	storage      *storage.Manager
	collector    *sysmonitor.Collector
	autochat     *autochat.Client
	publicOrigin string
	mux          *http.ServeMux
}

func New(
	repository *query.Repository,
	storageManager *storage.Manager,
	collector *sysmonitor.Collector,
	autochatClient *autochat.Client,
	publicOrigin string,
	static http.Handler,
) http.Handler {
	server := &Server{
		repository:   repository,
		storage:      storageManager,
		collector:    collector,
		autochat:     autochatClient,
		publicOrigin: publicOrigin,
		mux:          http.NewServeMux(),
	}
	server.routes(static)
	return securityHeaders(server.mux)
}

func (s *Server) routes(static http.Handler) {
	s.mux.HandleFunc("GET /api/events", s.listEvents)
	s.mux.HandleFunc("GET /api/events/{id}", s.getEvent)
	for part := range query.EventRawColumns {
		s.mux.HandleFunc(
			"GET /api/events/{id}/raw/"+part,
			s.downloadEventRaw(part),
		)
	}
	s.mux.HandleFunc("GET /api/filters", s.filters)
	s.mux.HandleFunc("GET /api/stats", s.stats)
	s.mux.HandleFunc("GET /api/overview", s.overview)
	s.mux.HandleFunc("GET /api/bot-status", s.botStatus)
	s.mux.HandleFunc("GET /api/diagnostics/groups", s.diagnosticGroups)
	s.mux.HandleFunc("GET /api/diagnostics/{id}", s.downloadDiagnostic)
	s.mux.HandleFunc("GET /api/storage", s.storageStats)
	s.mux.HandleFunc("GET /api/system/status", s.systemStatus)
	s.mux.HandleFunc("GET /api/system/history", s.systemHistory)
	s.mux.HandleFunc(
		"POST /api/storage/cleanup/preview",
		s.cleanupPreview,
	)
	s.mux.HandleFunc("POST /api/storage/cleanup", s.cleanup)
	s.mux.HandleFunc("GET /api/autochat", s.autochatStatus)
	s.mux.HandleFunc("GET /api/autochat/activity", s.autochatActivity)
	s.mux.HandleFunc("GET /api/autochat/history", s.autochatHistory)
	s.mux.HandleFunc("GET /api/autochat/maintenance", s.autochatMaintenance)
	s.mux.HandleFunc("GET /api/autochat/digest", s.autochatDigest)
	s.mux.HandleFunc("GET /api/autochat/groups/{id}", s.autochatGroup)
	s.mux.HandleFunc("GET /api/autochat/groups/{id}/tokens", s.autochatGroupTokens)
	s.mux.HandleFunc("GET /api/autochat/groups/{id}/looks", s.autochatGroupLooks)
	s.mux.Handle("GET /", static)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// Nginx only adds HSTS; every other response header lives here.
		header := writer.Header()
		header.Set("Cache-Control", "no-store")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		// style-src needs 'unsafe-inline' for style attributes in the markup
		// and the generated chart SVG.
		header.Set(
			"Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; "+
				"style-src 'self' 'unsafe-inline'; "+
				"frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
		)
		next.ServeHTTP(writer, request)
	})
}

func (s *Server) listEvents(
	writer http.ResponseWriter,
	request *http.Request,
) {
	filters, err := parseEventFilters(request)
	if err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.repository.ListEvents(request.Context(), filters)
	if err != nil {
		s.internalError(writer, "list events", err)
		return
	}
	writeJSON(writer, http.StatusOK, page)
}

func (s *Server) getEvent(writer http.ResponseWriter, request *http.Request) {
	id, err := positiveID(request.PathValue("id"))
	if err != nil {
		writeError(writer, http.StatusBadRequest, "invalid event id")
		return
	}
	event, err := s.repository.GetEvent(request.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(writer, http.StatusNotFound, "event not found")
		return
	}
	if err != nil {
		s.internalError(writer, "get event", err)
		return
	}
	writeJSON(writer, http.StatusOK, event)
}

func (s *Server) downloadEventRaw(part string) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		id, err := positiveID(request.PathValue("id"))
		if err != nil {
			writeError(writer, http.StatusBadRequest, "invalid event id")
			return
		}
		payload, err := s.repository.EventRaw(request.Context(), id, part)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(writer, http.StatusNotFound, "raw event data not found")
			return
		}
		if err != nil {
			s.internalError(writer, "read event raw data", err)
			return
		}
		s.servePayload(writer, payload, true)
	}
}

func (s *Server) downloadDiagnostic(
	writer http.ResponseWriter,
	request *http.Request,
) {
	id, err := positiveID(request.PathValue("id"))
	if err != nil {
		writeError(writer, http.StatusBadRequest, "invalid diagnostic id")
		return
	}
	payload, err := s.repository.DiagnosticRaw(request.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(writer, http.StatusNotFound, "diagnostic not found")
		return
	}
	if err != nil {
		s.internalError(writer, "read diagnostic", err)
		return
	}
	s.servePayload(writer, payload, false)
}

const maxPayloadBytes = 64 << 20

// servePayload decompresses fully before writing anything; reading to EOF
// checks the gzip CRC, so a corrupt payload never leaks partially.
func (s *Server) servePayload(
	writer http.ResponseWriter,
	payload query.RawPayload,
	attachment bool,
) {
	reader, err := gzip.NewReader(bytes.NewReader(payload.Compressed))
	if err != nil {
		s.internalError(writer, "open diagnostic payload", err)
		return
	}
	defer reader.Close()
	content, err := io.ReadAll(io.LimitReader(reader, maxPayloadBytes+1))
	if err != nil {
		s.internalError(writer, "read diagnostic payload", err)
		return
	}
	if len(content) > maxPayloadBytes {
		s.internalError(
			writer,
			"read diagnostic payload",
			errors.New("decompressed payload exceeds size limit"),
		)
		return
	}

	disposition := "inline"
	if attachment {
		disposition = "attachment"
	}
	writer.Header().Set("Content-Type", payload.ContentType)
	writer.Header().Set(
		"Content-Disposition",
		fmt.Sprintf(`%s; filename="%s"`, disposition, payload.Filename),
	)
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(content)
}

func (s *Server) filters(writer http.ResponseWriter, request *http.Request) {
	filters, err := s.repository.Filters(request.Context())
	if err != nil {
		s.internalError(writer, "list filters", err)
		return
	}
	writeJSON(writer, http.StatusOK, filters)
}

func (s *Server) stats(writer http.ResponseWriter, request *http.Request) {
	filters, err := parseEventFilters(request)
	if err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	stats, err := s.repository.Stats(request.Context(), filters)
	if err != nil {
		s.internalError(writer, "query stats", err)
		return
	}
	writeJSON(writer, http.StatusOK, stats)
}

func (s *Server) overview(writer http.ResponseWriter, request *http.Request) {
	overview, err := s.repository.Overview(request.Context(), time.Now())
	if err != nil {
		s.internalError(writer, "query overview", err)
		return
	}
	writeJSON(writer, http.StatusOK, overview)
}

func (s *Server) botStatus(
	writer http.ResponseWriter,
	request *http.Request,
) {
	bots, err := s.repository.BotStatus(request.Context(), time.Now())
	if err != nil {
		s.internalError(writer, "query bot status", err)
		return
	}
	online := len(bots) > 0
	for _, bot := range bots {
		if !bot.Online {
			online = false
			break
		}
	}
	writeJSON(
		writer,
		http.StatusOK,
		map[string]any{"online": online, "bots": bots},
	)
}

func (s *Server) diagnosticGroups(
	writer http.ResponseWriter,
	request *http.Request,
) {
	values := request.URL.Query()
	filters := query.DiagnosticFilters{
		Level:  strings.TrimSpace(values.Get("level")),
		Plugin: strings.TrimSpace(values.Get("plugin")),
	}
	switch filters.Level {
	case "", "WARNING", "ERROR", "CRITICAL":
	default:
		writeError(
			writer,
			http.StatusBadRequest,
			"level must be WARNING, ERROR, or CRITICAL",
		)
		return
	}
	var err error
	filters.FromMS, filters.ToMS, err = parseTimeRange(
		values.Get("from"),
		values.Get("to"),
	)
	if err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	groups, err := s.repository.DiagnosticGroups(request.Context(), filters)
	if err != nil {
		s.internalError(writer, "group diagnostics", err)
		return
	}
	writeJSON(writer, http.StatusOK, groups)
}

func (s *Server) storageStats(
	writer http.ResponseWriter,
	request *http.Request,
) {
	stats, err := s.storage.Stats(request.Context())
	if err != nil {
		s.internalError(writer, "query storage usage", err)
		return
	}
	writeJSON(writer, http.StatusOK, stats)
}

type cutoffRequest struct {
	CutoffMS int64 `json:"cutoff_ms"`
}

func (s *Server) cleanupPreview(
	writer http.ResponseWriter,
	request *http.Request,
) {
	cutoff, ok := s.parseCutoffMutation(writer, request)
	if !ok {
		return
	}
	preview, err := s.storage.Preview(request.Context(), cutoff)
	if errors.Is(err, storage.ErrFutureCutoff) {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		s.internalError(writer, "preview cleanup", err)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"preview": preview})
}

func (s *Server) cleanup(
	writer http.ResponseWriter,
	request *http.Request,
) {
	cutoff, ok := s.parseCutoffMutation(writer, request)
	if !ok {
		return
	}
	result, err := s.storage.Cleanup(request.Context(), cutoff)
	if errors.Is(err, storage.ErrBusy) {
		writeError(writer, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, storage.ErrFutureCutoff) {
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		s.internalError(writer, "cleanup storage", err)
		return
	}
	slog.Info(
		"webconsole storage cleanup completed",
		"cutoff",
		result.Cutoff,
		"responses_deleted",
		result.ResponsesDeleted,
		"diagnostics_deleted",
		result.DiagnosticsDeleted,
		"autochat_deleted",
		result.AutochatDeleted,
	)
	writeJSON(writer, http.StatusOK, result)
}

func (s *Server) parseCutoffMutation(
	writer http.ResponseWriter,
	request *http.Request,
) (time.Time, bool) {
	if !s.validateMutation(writer, request) {
		return time.Time{}, false
	}
	var body cutoffRequest
	if err := decodeJSONBody(writer, request, &body); err != nil {
		writeError(writer, http.StatusBadRequest, err.Error())
		return time.Time{}, false
	}
	if body.CutoffMS <= 0 {
		writeError(writer, http.StatusBadRequest, "invalid cutoff")
		return time.Time{}, false
	}
	return time.UnixMilli(body.CutoffMS), true
}

// validateMutation blocks cross-site requests: browsers attach Basic Auth
// automatically, but a cross-origin JSON POST carries a foreign Origin.
func (s *Server) validateMutation(
	writer http.ResponseWriter,
	request *http.Request,
) bool {
	mediaType, _, err := mime.ParseMediaType(
		request.Header.Get("Content-Type"),
	)
	if err != nil || mediaType != "application/json" {
		writeError(
			writer,
			http.StatusUnsupportedMediaType,
			"Content-Type must be application/json",
		)
		return false
	}
	origin, err := url.Parse(request.Header.Get("Origin"))
	if err != nil || origin.Scheme+"://"+origin.Host != s.publicOrigin {
		writeError(writer, http.StatusForbidden, "Origin is not allowed")
		return false
	}
	return true
}

func decodeJSONBody(
	writer http.ResponseWriter,
	request *http.Request,
	target any,
) error {
	request.Body = http.MaxBytesReader(writer, request.Body, 8<<10)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errors.New("invalid JSON request body")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain one JSON object")
	}
	return nil
}

func parseEventFilters(request *http.Request) (query.EventFilters, error) {
	values := request.URL.Query()
	filters := query.EventFilters{
		Status:  strings.TrimSpace(values.Get("status")),
		GroupID: strings.TrimSpace(values.Get("group_id")),
		Plugin:  strings.TrimSpace(values.Get("plugin")),
		Limit:   parseLimit(values.Get("limit")),
	}
	if filters.Status != "" &&
		filters.Status != "success" && filters.Status != "failure" {
		return query.EventFilters{}, errors.New(
			"status must be success or failure",
		)
	}
	if len(filters.GroupID) > 32 || len(filters.Plugin) > 256 {
		return query.EventFilters{}, errors.New("filter value is too long")
	}
	var err error
	filters.FromMS, filters.ToMS, err = parseTimeRange(
		values.Get("from"),
		values.Get("to"),
	)
	if err != nil {
		return query.EventFilters{}, err
	}
	filters.CursorMS, filters.CursorID, err = parseCursor(values.Get("cursor"))
	if err != nil {
		return query.EventFilters{}, err
	}
	return filters, nil
}

func parseCursor(value string) (int64, int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, nil
	}
	return query.DecodeCursor(value)
}

// parseTimeRange reads optional Unix-millisecond bounds.
func parseTimeRange(from, to string) (*int64, *int64, error) {
	fromMS, err := parseOptionalMS(from)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid from time: %w", err)
	}
	toMS, err := parseOptionalMS(to)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid to time: %w", err)
	}
	if fromMS != nil && toMS != nil {
		if *fromMS > *toMS {
			return nil, nil, errors.New("from must not be later than to")
		}
		const maximumRange = int64(366 * 24 * time.Hour / time.Millisecond)
		if *toMS-*fromMS > maximumRange {
			return nil, nil, errors.New("time range cannot exceed 366 days")
		}
	}
	return fromMS, toMS, nil
}

func parseOptionalMS(value string) (*int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	milliseconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || milliseconds <= 0 {
		return nil, errors.New("must be positive Unix milliseconds")
	}
	return &milliseconds, nil
}

func parseLimit(value string) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 50
	}
	return min(parsed, 200)
}

func positiveID(value string) (int64, error) {
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("id must be positive")
	}
	return id, nil
}

func (s *Server) systemStatus(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, http.StatusOK, s.collector.Status())
}

func (s *Server) systemHistory(
	writer http.ResponseWriter,
	request *http.Request,
) {
	history, err := s.collector.History(
		request.Context(),
		request.URL.Query().Get("window"),
	)
	if err != nil {
		s.internalError(writer, "get system history", err)
		return
	}
	writeJSON(writer, http.StatusOK, history)
}

func (s *Server) autochatStatus(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, http.StatusOK, s.autochat.Status())
}

// autochatActivity is separate from the status the sidebar polls every 3
// seconds: it carries the life line and diaries and changes once a minute.
func (s *Server) autochatActivity(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, http.StatusOK, s.autochat.Activity())
}

func (s *Server) autochatHistory(
	writer http.ResponseWriter,
	request *http.Request,
) {
	history, err := s.repository.AutochatHistory(request.Context(), time.Now())
	if err != nil {
		s.internalError(writer, "query autochat history", err)
		return
	}
	writeJSON(writer, http.StatusOK, history)
}

func (s *Server) autochatMaintenance(
	writer http.ResponseWriter,
	request *http.Request,
) {
	runs, err := s.repository.AutochatMaintenance(request.Context())
	if err != nil {
		s.internalError(writer, "query autochat maintenance", err)
		return
	}
	writeJSON(writer, http.StatusOK, runs)
}

func (s *Server) autochatDigest(
	writer http.ResponseWriter,
	request *http.Request,
) {
	day := request.URL.Query().Get("day")
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		writeError(writer, http.StatusBadRequest, "day must be YYYY-MM-DD")
		return
	}
	s.forwardAutochat(writer, request, "/digest?day="+day)
}

func (s *Server) autochatGroup(
	writer http.ResponseWriter,
	request *http.Request,
) {
	id, err := positiveID(request.PathValue("id"))
	if err != nil {
		writeError(writer, http.StatusBadRequest, "invalid group id")
		return
	}
	s.forwardAutochat(writer, request, fmt.Sprintf("/groups/%d", id))
}

func (s *Server) autochatGroupTokens(
	writer http.ResponseWriter,
	request *http.Request,
) {
	id, err := positiveID(request.PathValue("id"))
	if err != nil {
		writeError(writer, http.StatusBadRequest, "invalid group id")
		return
	}
	hours := request.URL.Query().Get("hours")
	if hours != "24" && hours != "168" && hours != "720" {
		writeError(writer, http.StatusBadRequest, "hours must be 24, 168 or 720")
		return
	}
	s.forwardAutochat(
		writer,
		request,
		fmt.Sprintf("/groups/%d/tokens?hours=%s", id, hours),
	)
}

func (s *Server) autochatGroupLooks(
	writer http.ResponseWriter,
	request *http.Request,
) {
	id, err := positiveID(request.PathValue("id"))
	if err != nil {
		writeError(writer, http.StatusBadRequest, "invalid group id")
		return
	}
	var before int64
	if value := request.URL.Query().Get("before"); value != "" {
		if before, err = positiveID(value); err != nil {
			writeError(writer, http.StatusBadRequest, "invalid before id")
			return
		}
	}
	looks, err := s.repository.AutochatLooks(
		request.Context(),
		strconv.FormatInt(id, 10),
		before,
	)
	if err != nil {
		s.internalError(writer, "query autochat looks", err)
		return
	}
	writeJSON(writer, http.StatusOK, looks)
}

// forwardAutochat relays one read-only request. Being unreachable is normal
// while autochat restarts, so it is a 503 for the page and not logged.
func (s *Server) forwardAutochat(
	writer http.ResponseWriter,
	request *http.Request,
	path string,
) {
	status, body, err := s.autochat.Forward(request.Context(), path)
	if err != nil {
		writeError(writer, http.StatusServiceUnavailable, err.Error())
		return
	}
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.WriteHeader(status)
	_, _ = writer.Write(body)
}

func (s *Server) internalError(
	writer http.ResponseWriter,
	operation string,
	err error,
) {
	slog.Error(operation, "error", err)
	writeError(writer, http.StatusInternalServerError, "internal server error")
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.WriteHeader(status)
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		slog.Error("encode JSON response", "error", err)
	}
}

func writeError(writer http.ResponseWriter, status int, message string) {
	writeJSON(writer, status, map[string]string{"error": message})
}

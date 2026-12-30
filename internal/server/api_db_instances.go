package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/proshik/krill/internal/api"
)

func dbInstanceIdentity(w http.ResponseWriter, r *http.Request, operator bool) (api.Identity, bool) {
	id, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return id, false
	}
	if err := api.CheckDBInstanceAccess(id, operator); err != nil {
		writeAPIError(w, r, err)
		return id, false
	}
	return id, true
}

func dbInstanceResult(w http.ResponseWriter, r *http.Request, status int, out any, err error) {
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(out); err != nil {
		logFrom(r).Warn("write database instance response failed")
	}
}

func dbInstanceBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.RuntimeBodyLimit))
	if err != nil {
		writeAPIError(w, r, api.Invalid("invalid database instance request body"))
		return nil, false
	}
	return raw, true
}

func (s *Server) apiListDBInstances(w http.ResponseWriter, r *http.Request) {
	id, ok := dbInstanceIdentity(w, r, false)
	if !ok {
		return
	}
	var after int64
	if q := r.URL.Query(); len(q) != 0 {
		var err error
		after, err = strconv.ParseInt(q.Get("after_id"), 10, 64)
		if err != nil || after < 0 || len(q) != 1 || len(q["after_id"]) != 1 {
			writeAPIError(w, r, api.Invalid("expected a nonnegative after ID"))
			return
		}
	}
	out, err := s.apiSvc.ListDBInstances(r.Context(), id, after)
	dbInstanceResult(w, r, http.StatusOK, out, err)
}

func (s *Server) apiGetDBInstance(w http.ResponseWriter, r *http.Request) {
	id, ok := dbInstanceIdentity(w, r, false)
	if !ok {
		return
	}
	out, err := s.apiSvc.GetDBInstance(r.Context(), id, databaseID(r))
	dbInstanceResult(w, r, http.StatusOK, out, err)
}

func (s *Server) apiDBInstancePlacement(w http.ResponseWriter, r *http.Request) {
	id, ok := dbInstanceIdentity(w, r, true)
	if !ok {
		return
	}
	out, err := s.apiSvc.DBInstancePlacement(r.Context(), id, databaseID(r))
	dbInstanceResult(w, r, http.StatusOK, out, err)
}

func (s *Server) apiDBInstanceDiagnostics(w http.ResponseWriter, r *http.Request) {
	id, ok := dbInstanceIdentity(w, r, true)
	if !ok {
		return
	}
	out, err := s.apiSvc.DBInstanceDiagnostics(r.Context(), id, databaseID(r))
	dbInstanceResult(w, r, http.StatusOK, out, err)
}

func (s *Server) apiCreateDBInstance(w http.ResponseWriter, r *http.Request) {
	id, ok := dbInstanceIdentity(w, r, true)
	if !ok {
		return
	}
	raw, ok := dbInstanceBody(w, r)
	if !ok {
		return
	}
	out, created, err := s.apiSvc.CreateDBInstance(r.Context(), id, raw)
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	dbInstanceResult(w, r, status, out, err)
}

func (s *Server) apiDBInstanceAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := dbInstanceIdentity(w, r, true)
		if !ok {
			return
		}
		raw, ok := dbInstanceBody(w, r)
		if !ok {
			return
		}
		out, err := s.apiSvc.RunDBInstanceOperation(r.Context(), id, databaseID(r), action, raw)
		status := http.StatusOK
		if out.State == "accepted" {
			status = http.StatusAccepted
		}
		dbInstanceResult(w, r, status, out, err)
	}
}

func (s *Server) apiGetDBInstanceOperation(w http.ResponseWriter, r *http.Request) {
	id, ok := dbInstanceIdentity(w, r, true)
	if !ok {
		return
	}
	out, err := s.apiSvc.GetDBInstanceOperation(r.Context(), id, databaseID(r), chi.URLParam(r, "requestID"))
	dbInstanceResult(w, r, http.StatusOK, out, err)
}

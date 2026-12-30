package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"rowsmith/internal/driver"
	"rowsmith/internal/id"
	"rowsmith/internal/migrate"
	"rowsmith/internal/session"
	"rowsmith/internal/store"
)

const maxMigrations = 3 // running at once, server-wide

// migrations tracks runs in progress.
type migrations struct {
	mu   sync.Mutex
	jobs map[string]*migrationJob
}

type migrationJob struct {
	job    *migrate.Job
	userID string
	target string
}

type endpointReq struct {
	ConnectionID string `json:"connectionId"`
	Database     string `json:"database"`
	Schema       string `json:"schema"`
}

// endpoint opens one side of a migration after checking access.
type openEndpoint struct {
	conn  *store.Connection
	lease *session.Lease
	ep    migrate.Endpoint
}

func (s *Server) openEndpoint(ctx context.Context, rc *reqCtx, req endpointReq, write bool) (*openEndpoint, error) {
	c, err := s.endpointConn(ctx, rc, req, write)
	if err != nil {
		return nil, err
	}
	octx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	lease, err := s.sessions.Acquire(octx, c, !write)
	if err != nil {
		return nil, statusErr{502, "could not connect to " + c.Name + ": " + err.Error()}
	}
	srv, _ := lease.Conn.Server(octx)
	return &openEndpoint{conn: c, lease: lease, ep: migrate.Endpoint{Conn: lease.Conn, Info: lease.Driver.Info(), Server: srv,
		Scope: driver.Scope{Database: req.Database, Schema: req.Schema}}}, nil
}

// endpointConn returns the connection of one side of a migration, if the
// current person may read from it, or write to it.
func (s *Server) endpointConn(ctx context.Context, rc *reqCtx, req endpointReq, write bool) (*store.Connection, error) {
	c, err := s.readableConn(ctx, rc, req.ConnectionID)
	if err != nil {
		return nil, err
	}
	if write {
		acc, err := s.store.AccessFor(ctx, c, rc.user.ID)
		if err != nil {
			return nil, err
		}
		if !effectiveAccess(rc.user, acc).AtLeast(store.AccessWrite) {
			return nil, statusErr{403, "you need write access to " + c.Name + " to migrate into it"}
		}
		if c.ReadOnly {
			return nil, statusErr{400, c.Name + " is read-only"}
		}
	}
	return c, nil
}

// route is both sides of a migration, opened.
type route struct{ src, dst *openEndpoint }

func (s *Server) openRoute(ctx context.Context, rc *reqCtx, source, target endpointReq) (*route, error) {
	src, err := s.openEndpoint(ctx, rc, source, false)
	if err != nil {
		return nil, err
	}
	dst, err := s.openEndpoint(ctx, rc, target, true)
	if err != nil {
		src.lease.Release()
		return nil, err
	}
	return &route{src, dst}, nil
}

func (r *route) release() { r.src.lease.Release(); r.dst.lease.Release() }

// plan proposes how to copy the source as it is now.
func (r *route) plan(ctx context.Context, opts migrate.Options) (*migrate.Plan, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	p, err := migrate.BuildPlan(ctx, r.src.ep, r.dst.ep, opts)
	if err != nil {
		return nil, statusErr{400, err.Error()}
	}
	if r.dst.conn.Environment == "production" {
		p.Warnings = append([]string{r.dst.conn.Name + " is a production connection."}, p.Warnings...)
	}
	return p, nil
}

// reply is what the plan review shows.
func (r *route) reply(p *migrate.Plan) map[string]any {
	return map[string]any{"plan": p, "source": map[string]any{"label": endpointLabel(r.src), "engine": r.src.ep.Info.Name,
		"version": serverVersion(r.src.ep.Server), "environment": r.src.conn.Environment},
		"target": map[string]any{"label": endpointLabel(r.dst), "engine": r.dst.ep.Info.Name, "version": serverVersion(r.dst.ep.Server),
			"environment": r.dst.conn.Environment, "name": r.dst.conn.Name}}
}

func endpointLabel(o *openEndpoint) string {
	parts := []string{o.conn.Name}
	if sc := strings.Trim(o.ep.Scope.Database+"."+o.ep.Scope.Schema, "."); sc != "" {
		parts = append(parts, sc)
	}
	return strings.Join(parts, " · ")
}

func sameScope(a, b endpointReq) bool {
	return a.ConnectionID == b.ConnectionID && a.Database == b.Database && a.Schema == b.Schema
}

func (s *Server) planMigration(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	var req struct {
		Source  endpointReq     `json:"source"`
		Target  endpointReq     `json:"target"`
		Options migrate.Options `json:"options"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if sameScope(req.Source, req.Target) {
		writeErr(w, 400, "the source and the target are the same; choose another database or schema to copy into")
		return
	}
	rt, err := s.openRoute(r.Context(), rc, req.Source, req.Target)
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	defer rt.release()
	plan, err := rt.plan(r.Context(), req.Options)
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	writeJSON(w, 200, rt.reply(plan))
}

func serverVersion(s *driver.ServerInfo) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(s.Product + " " + s.Version)
}

func (s *Server) previewMigration(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	var req struct {
		Target endpointReq   `json:"target"`
		Plan   *migrate.Plan `json:"plan"`
		Table  string        `json:"table"`
	}
	if err := readJSON(r, &req); err != nil || req.Plan == nil {
		writeErr(w, 400, "send the plan and the table to preview")
		return
	}
	dst, err := s.openEndpoint(r.Context(), rc, req.Target, true)
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	defer dst.lease.Release()
	stmts, err := migrate.Preview(req.Plan, req.Table, dst.ep)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"statements": stmts})
}

func (s *Server) startMigration(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	var req struct {
		Source   endpointReq   `json:"source"`
		Target   endpointReq   `json:"target"`
		Plan     *migrate.Plan `json:"plan"`
		Confirm  string        `json:"confirm"`
		Template string        `json:"template"` // the one the plan was opened from, if any
	}
	if err := readJSON(r, &req); err != nil || req.Plan == nil {
		writeErr(w, 400, "send the reviewed plan")
		return
	}
	if sameScope(req.Source, req.Target) {
		writeErr(w, 400, "the source and the target are the same")
		return
	}
	if err := s.canStart(rc.user.ID, targetKey(req.Target)); err != nil {
		s.writeStatusErr(w, err)
		return
	}
	ctx := r.Context()
	if t, err := s.templateFor(ctx, rc, req.Template); err != nil || t == nil {
		req.Template = "" // deleted during the review: the plan still stands
	}
	rt, err := s.openRoute(ctx, rc, req.Source, req.Target)
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	jobID, err := s.launchMigration(ctx, rc, rt, req.Plan, req.Confirm, req.Template)
	if err != nil {
		rt.release()
		var ce confirmErr
		if errors.As(err, &ce) {
			writeErrDetail(w, 409, "confirm_required", ce.Error(), map[string]any{"name": ce.name, "production": ce.production, "replacing": ce.replacing})
			return
		}
		s.writeStatusErr(w, err)
		return
	}
	writeJSON(w, 202, map[string]any{"id": jobID})
}

func targetKey(t endpointReq) string { return t.ConnectionID + "|" + t.Database + "|" + t.Schema }

// canStart says why someone may not start a migration into a target now.
func (s *Server) canStart(userID, target string) error {
	s.migs.mu.Lock()
	defer s.migs.mu.Unlock()
	return s.migs.refuse(userID, target)
}

// claimTarget registers a job, unless another one is in its way. Checking
// and registering are one step, so of two starts at once only one goes on.
func (s *Server) claimTarget(j *migrationJob, jobID string) error {
	s.migs.mu.Lock()
	defer s.migs.mu.Unlock()
	if err := s.migs.refuse(j.userID, j.target); err != nil {
		return err
	}
	s.migs.jobs[jobID] = j
	return nil
}

func (s *Server) releaseTarget(jobID string) {
	s.migs.mu.Lock()
	delete(s.migs.jobs, jobID)
	s.migs.mu.Unlock()
}

// refuse needs the lock held.
func (m *migrations) refuse(userID, target string) error {
	mine := false
	for _, j := range m.jobs {
		if j.target == target {
			return statusErr{409, "a migration into this target is already running"}
		}
		mine = mine || j.userID == userID
	}
	if mine {
		return statusErr{409, "you have a migration running; wait for it to finish or cancel it"}
	}
	if len(m.jobs) >= maxMigrations {
		return statusErr{429, "too many migrations are running; try again when one finishes"}
	}
	return nil
}

// confirmErr asks for the target connection's name, before writing to a
// production connection or replacing tables.
type confirmErr struct {
	name                  string
	production, replacing bool
}

func (confirmErr) Error() string { return "type the target connection's name to confirm" }

// launchMigration checks a reviewed plan and starts it. The run releases
// the route when it ends; on an error that stays with the caller.
func (s *Server) launchMigration(ctx context.Context, rc *reqCtx, rt *route, p *migrate.Plan, confirm, template string) (string, error) {
	src, dst := rt.src, rt.dst
	if err := migrate.Validate(p, src.ep, dst.ep); err != nil {
		return "", statusErr{400, err.Error()}
	}
	// Which targets exist is checked here, not taken from the plan: the
	// browser may have renamed tables since it was made.
	existing := map[string]bool{}
	if objs, err := dst.ep.Conn.Objects(ctx, dst.ep.Scope); err == nil {
		for _, o := range objs {
			existing[strings.ToLower(o.Name)] = true
		}
	}
	replacing := false
	for _, t := range p.Tables {
		t.Exists = existing[strings.ToLower(t.Target)]
		replacing = replacing || (t.Include && t.Exists && p.Options.Existing == "replace")
	}
	if (dst.conn.Environment == "production" || replacing) && strings.TrimSpace(confirm) != dst.conn.Name {
		return "", confirmErr{name: dst.conn.Name, production: dst.conn.Environment == "production", replacing: replacing}
	}

	j := migrate.NewJob(id.New(), p)
	planJSON, _ := json.Marshal(p)
	m := &store.Migration{ID: j.ID, UserID: rc.user.ID, SourceID: src.conn.ID, SourceLabel: endpointLabel(src), TargetID: dst.conn.ID,
		TargetLabel: endpointLabel(dst), Status: "running", Tables: len(j.View().Tables), Plan: string(planJSON), StartedAt: store.Now(), TemplateID: template}
	target := targetKey(endpointReq{ConnectionID: dst.conn.ID, Database: dst.ep.Scope.Database, Schema: dst.ep.Scope.Schema})
	if err := s.claimTarget(&migrationJob{job: j, userID: rc.user.ID, target: target}, j.ID); err != nil {
		return "", err
	}
	if err := s.store.CreateMigration(ctx, m); err != nil {
		s.releaseTarget(j.ID)
		return "", err
	}
	detail := map[string]any{"migration": j.ID, "tables": m.Tables, "data": p.Options.Data, "existing": p.Options.Existing}
	if template != "" {
		detail["template"] = template
	}
	s.audit(ctx, rc, "migration.started", m.SourceLabel+" → "+m.TargetLabel, detail)
	uid, ip := rc.user.ID, rc.ip
	go func() {
		defer rt.release()
		j.Run(context.Background(), p, src.ep, dst.ep)
		v := j.View()
		for _, t := range v.Tables {
			m.Rows += t.Rows
		}
		m.Status, m.FinishedAt = v.Status, v.Finished
		report, _ := json.Marshal(v)
		m.Report = string(report)
		bg := context.Background()
		if err := s.store.FinishMigration(bg, m); err != nil {
			s.log.Error("could not record a migration", "err", err)
		}
		s.releaseTarget(j.ID)
		_ = s.store.Audit(bg, uid, ip, "migration."+v.Status, m.SourceLabel+" → "+m.TargetLabel, map[string]any{"migration": j.ID,
			"tables": m.Tables, "rows": m.Rows, "error": v.Error})
	}()
	return j.ID, nil
}

func (s *Server) migrationFor(w http.ResponseWriter, r *http.Request, rc *reqCtx) (*store.Migration, bool) {
	m, err := s.store.MigrationByID(r.Context(), r.PathValue("id"))
	if err != nil || (m.UserID != rc.user.ID && !rc.user.Role.AtLeast(store.RoleAdmin)) {
		writeErr(w, 404, "migration not found")
		return nil, false
	}
	return m, true
}

func (s *Server) migrationView(rc *reqCtx, m *store.Migration) map[string]any {
	if m.UserID != rc.user.ID {
		m.TemplateID, m.TemplateName = "", "" // it may be private
	}
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	s.migs.mu.Lock()
	live, ok := s.migs.jobs[m.ID]
	s.migs.mu.Unlock()
	if ok {
		v := live.job.View()
		out["progress"] = v
		var rows int64
		for _, t := range v.Tables {
			rows += t.Rows
		}
		out["rows"] = rows
	} else {
		var v migrate.JobView
		if json.Unmarshal([]byte(m.Report), &v) == nil && v.Started > 0 {
			out["progress"] = v
		}
	}
	return out
}

func (s *Server) listMigrations(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	owner := rc.user.ID
	if r.URL.Query().Get("all") == "1" && rc.user.Role.AtLeast(store.RoleAdmin) {
		owner = ""
	}
	list, err := s.store.ListMigrations(r.Context(), owner, 50)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, m := range list {
		v := s.migrationView(rc, m)
		delete(v, "progress")
		out = append(out, v)
	}
	writeJSON(w, 200, out)
}

func (s *Server) getMigration(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	m, ok := s.migrationFor(w, r, rc)
	if !ok {
		return
	}
	out := s.migrationView(rc, m)
	var p migrate.Plan
	if json.Unmarshal([]byte(m.Plan), &p) == nil {
		out["plan"] = p
	}
	writeJSON(w, 200, out)
}

func (s *Server) cancelMigration(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	m, ok := s.migrationFor(w, r, rc)
	if !ok {
		return
	}
	s.migs.mu.Lock()
	live, running := s.migs.jobs[m.ID]
	s.migs.mu.Unlock()
	if !running {
		writeErr(w, 409, "this migration is not running")
		return
	}
	live.job.Cancel()
	s.audit(r.Context(), rc, "migration.cancel", m.SourceLabel+" → "+m.TargetLabel, map[string]any{"migration": m.ID})
	writeJSON(w, 200, map[string]any{"ok": true})
}

// StopMigrations cancels running migrations at shutdown.
func (s *Server) StopMigrations() {
	s.migs.mu.Lock()
	jobs := make([]*migrationJob, 0, len(s.migs.jobs))
	for _, j := range s.migs.jobs {
		jobs = append(jobs, j)
	}
	s.migs.mu.Unlock()
	for _, j := range jobs {
		j.job.Cancel()
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.migs.mu.Lock()
		n := len(s.migs.jobs)
		s.migs.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

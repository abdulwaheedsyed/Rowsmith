package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"rowsmith/internal/driver"
	"rowsmith/internal/id"
	"rowsmith/internal/migrate"
	"rowsmith/internal/store"
)

// Migration templates: the choices made in a plan review, saved to run
// again. Opening one makes a new plan from the source as it is now and lays
// the choices over it, so the review shows what changed meanwhile.

// How usable one side of a template is for the person asking.
const (
	sideOK          = "ok"
	sideDeleted     = "deleted"      // the connection is gone
	sideNoAccess    = "no_access"    // it isn't shared with them
	sideReadOnly    = "read_only"    // a target they may not write to
	sideOtherEngine = "other_engine" // the connection was changed to another engine
)

type templateSide struct {
	ConnectionID string `json:"connectionId"`
	Name         string `json:"name"`
	Engine       string `json:"engine"`
	Database     string `json:"database"`
	Schema       string `json:"schema"`
	State        string `json:"state"`
}

func (s templateSide) endpoint() endpointReq {
	return endpointReq{ConnectionID: s.ConnectionID, Database: s.Database, Schema: s.Schema}
}

type templateRun struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	StartedAt int64  `json:"startedAt"`
}

type templateView struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Visibility  string       `json:"visibility"`
	OwnerID     string       `json:"ownerId"`
	OwnerName   string       `json:"ownerName"`
	Source      templateSide `json:"source"`
	Target      templateSide `json:"target"`
	Tables      int          `json:"tables"`
	NewTables   bool         `json:"newTables"`
	CanEdit     bool         `json:"canEdit"` // the owner and admins
	CanRun      bool         `json:"canRun"`
	LastRun     *templateRun `json:"lastRun,omitempty"` // the person's own
	CreatedAt   int64        `json:"createdAt"`
	UpdatedAt   int64        `json:"updatedAt"`
}

// templateFor returns a template the current person may see: their own, or
// one shared with the team.
func (s *Server) templateFor(ctx context.Context, rc *reqCtx, templateID string) (*store.MigrationTemplate, error) {
	t, err := s.store.TemplateByID(ctx, templateID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && t.OwnerID != rc.user.ID && t.Visibility != "team") {
		return nil, statusErr{404, "template not found"}
	}
	return t, err
}

func managesTemplate(rc *reqCtx, t *store.MigrationTemplate) bool {
	return t.OwnerID == rc.user.ID || rc.user.Role.AtLeast(store.RoleAdmin)
}

// auditName keeps the name of a private template out of the audit log,
// which admins read.
func auditName(t *store.MigrationTemplate) string {
	if t.Visibility != "team" {
		return "private template"
	}
	return t.Name
}

func (s *Server) templateViews(ctx context.Context, rc *reqCtx, list ...*store.MigrationTemplate) ([]templateView, error) {
	conns, err := s.store.ConnectionsFor(ctx, rc.user.ID)
	if err != nil {
		return nil, err
	}
	byID := map[string]store.VisibleConnection{}
	for _, c := range conns {
		byID[c.ID] = c
	}
	runs, err := s.store.LastTemplateRuns(ctx, rc.user.ID)
	if err != nil {
		return nil, err
	}
	out := make([]templateView, 0, len(list))
	for _, t := range list {
		v := templateView{ID: t.ID, Name: t.Name, Description: t.Description, Visibility: t.Visibility, OwnerID: t.OwnerID, OwnerName: t.OwnerName,
			Tables: t.Tables, NewTables: t.NewTables, CanEdit: managesTemplate(rc, t), CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt}
		// Someone who can't open a connection doesn't learn what it is
		// called or holds, unless they manage the template.
		side := func(x store.TemplateSide, write bool) templateSide {
			c, ok := byID[x.ConnectionID]
			if !ok {
				hidden := templateSide{Engine: x.Engine, State: sideNoAccess}
				if x.ConnectionID == "" {
					hidden.State = sideDeleted
				}
				if v.CanEdit {
					hidden.Name, hidden.Database, hidden.Schema = x.Name, x.Database, x.Schema
				}
				return hidden
			}
			o := templateSide{ConnectionID: c.ID, Name: c.Name, Engine: x.Engine, Database: x.Database, Schema: x.Schema, State: sideOK}
			switch {
			case c.Driver != x.Engine:
				o.State = sideOtherEngine
			case write && (c.ReadOnly || !effectiveAccess(rc.user, c.Access).AtLeast(store.AccessWrite)):
				o.State = sideReadOnly
			}
			return o
		}
		v.Source, v.Target = side(t.Source, false), side(t.Target, true)
		v.CanRun = v.Source.State == sideOK && v.Target.State == sideOK
		if m := runs[t.ID]; m != nil {
			v.LastRun = &templateRun{ID: m.ID, Status: m.Status, StartedAt: m.StartedAt}
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *Server) writeTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx, status int, t *store.MigrationTemplate) {
	v, err := s.templateViews(r.Context(), rc, t)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, status, v[0])
}

func (s *Server) listTemplates(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	list, err := s.store.TemplatesFor(r.Context(), rc.user.ID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out, err := s.templateViews(r.Context(), rc, list...)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) getTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	t, err := s.templateFor(r.Context(), rc, r.PathValue("id"))
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	s.writeTemplate(w, r, rc, 200, t)
}

// templateReq creates or changes a template. A field left out stays as it
// is; a reviewed plan comes with the source and target it was made for.
type templateReq struct {
	Name        *string       `json:"name"`
	Description *string       `json:"description"`
	Visibility  *string       `json:"visibility"`
	NewTables   *bool         `json:"newTables"`
	Source      endpointReq   `json:"source"`
	Target      endpointReq   `json:"target"`
	Plan        *migrate.Plan `json:"plan"`
}

// apply checks a request and copies it into the template.
func (s *Server) applyTemplate(ctx context.Context, rc *reqCtx, t *store.MigrationTemplate, req *templateReq) error {
	if req.Name != nil {
		t.Name = strings.TrimSpace(*req.Name)
	}
	if req.Description != nil {
		t.Description = strings.TrimSpace(*req.Description)
	}
	if req.Visibility != nil {
		t.Visibility = *req.Visibility
	}
	if req.NewTables != nil {
		t.NewTables = *req.NewTables
	}
	if t.Visibility != "team" {
		t.Visibility = "private"
	}
	switch {
	case t.Name == "":
		return statusErr{400, "give the template a name"}
	case utf8.RuneCountInString(t.Name) > 200:
		return statusErr{400, "the name is too long (200 characters at most)"}
	case utf8.RuneCountInString(t.Description) > 2000:
		return statusErr{400, "the description is too long (2,000 characters at most)"}
	}
	if req.Plan == nil {
		return nil
	}
	if sameScope(req.Source, req.Target) {
		return statusErr{400, "the source and the target are the same"}
	}
	src, srcEnd, err := s.templateEnd(ctx, rc, req.Source, false)
	if err != nil {
		return err
	}
	dst, dstEnd, err := s.templateEnd(ctx, rc, req.Target, true)
	if err != nil {
		return err
	}
	if err := migrate.Validate(req.Plan, srcEnd, dstEnd); err != nil {
		return statusErr{400, err.Error()}
	}
	choices := migrate.ChoicesOf(req.Plan)
	b, err := json.Marshal(choices)
	if err != nil {
		return err
	}
	t.Source, t.Target, t.Tables, t.Choices = src, dst, choices.Included(), string(b)
	return nil
}

// templateEnd checks access to one side of a plan being saved. Nothing is
// opened: the plan was just made there.
func (s *Server) templateEnd(ctx context.Context, rc *reqCtx, req endpointReq, write bool) (store.TemplateSide, migrate.Endpoint, error) {
	c, err := s.endpointConn(ctx, rc, req, write)
	if err != nil {
		return store.TemplateSide{}, migrate.Endpoint{}, err
	}
	d, ok := driver.Get(c.Driver)
	if !ok {
		return store.TemplateSide{}, migrate.Endpoint{}, statusErr{400, "unknown database type " + c.Driver}
	}
	return store.TemplateSide{ConnectionID: c.ID, Name: c.Name, Engine: c.Driver, Database: req.Database, Schema: req.Schema},
		migrate.Endpoint{Info: d.Info(), Scope: driver.Scope{Database: req.Database, Schema: req.Schema}}, nil
}

func (s *Server) createTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	var req templateReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.Plan == nil {
		writeErr(w, 400, "send the reviewed plan")
		return
	}
	t := &store.MigrationTemplate{ID: id.New(), OwnerID: rc.user.ID, OwnerName: rc.user.Name}
	if err := s.applyTemplate(r.Context(), rc, t, &req); err != nil {
		s.writeStatusErr(w, err)
		return
	}
	if err := s.store.SaveTemplate(r.Context(), t); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.audit(r.Context(), rc, "migration.template_created", auditName(t), map[string]any{"template": t.ID, "visibility": t.Visibility})
	s.writeTemplate(w, r, rc, 201, t)
}

// managedTemplate is templateFor, for changes.
func (s *Server) managedTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx) (*store.MigrationTemplate, bool) {
	t, err := s.templateFor(r.Context(), rc, r.PathValue("id"))
	if err == nil && !managesTemplate(rc, t) {
		err = statusErr{403, "only its owner or an admin can change this template; duplicate it to make your own"}
	}
	if err != nil {
		s.writeStatusErr(w, err)
		return nil, false
	}
	return t, true
}

func (s *Server) updateTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	t, ok := s.managedTemplate(w, r, rc)
	if !ok {
		return
	}
	var req templateReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.applyTemplate(r.Context(), rc, t, &req); err != nil {
		s.writeStatusErr(w, err)
		return
	}
	if err := s.store.SaveTemplate(r.Context(), t); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.audit(r.Context(), rc, "migration.template_updated", auditName(t), map[string]any{"template": t.ID, "visibility": t.Visibility, "plan": req.Plan != nil})
	s.writeTemplate(w, r, rc, 200, t)
}

func (s *Server) deleteTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	t, ok := s.managedTemplate(w, r, rc)
	if !ok {
		return
	}
	if err := s.store.DeleteTemplate(r.Context(), t.ID); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.audit(r.Context(), rc, "migration.template_deleted", auditName(t), map[string]any{"template": t.ID})
	writeJSON(w, 200, map[string]any{"ok": true})
}

// duplicateTemplate makes a private copy that belongs to the current
// person, who must be able to use the original: the copy shows them all of
// it.
func (s *Server) duplicateTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	t, err := s.templateFor(r.Context(), rc, r.PathValue("id"))
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	v, err := s.templateViews(r.Context(), rc, t)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !v[0].CanEdit && !v[0].CanRun {
		writeErr(w, 403, "to duplicate this template you need read access to its source and write access to its target")
		return
	}
	cp := *t
	cp.ID, cp.OwnerID, cp.OwnerName, cp.Name, cp.Visibility, cp.CreatedAt = id.New(), rc.user.ID, rc.user.Name, t.Name+" (copy)", "private", 0
	if err := s.store.SaveTemplate(r.Context(), &cp); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	s.audit(r.Context(), rc, "migration.template_created", auditName(&cp), map[string]any{"template": cp.ID, "from": t.ID, "visibility": cp.Visibility})
	s.writeTemplate(w, r, rc, 201, &cp)
}

func engineName(engine string) string {
	if d, ok := driver.Get(engine); ok {
		return d.Info().Name
	}
	return engine
}

// templateSideFor settles which connection one side uses: the template's,
// or another of the same engine chosen in its place.
func (s *Server) templateSideFor(ctx context.Context, rc *reqCtx, v *templateView, which string, side templateSide, instead *endpointReq) (endpointReq, error) {
	// Planning on other connections would list the template's tables as
	// missing, so only those who may see them get that far.
	if instead == nil || !v.CanEdit {
		switch side.State {
		case sideDeleted:
			if v.CanEdit {
				return endpointReq{}, statusErr{409, "the " + which + " connection was deleted; choose another one"}
			}
			return endpointReq{}, statusErr{409, "the " + which + " connection was deleted; " + v.OwnerName + " or an admin can choose another one"}
		case sideNoAccess:
			return endpointReq{}, statusErr{403, "you have no access to the " + which + " connection of this template; ask for it to be shared with you"}
		}
	}
	end := side.endpoint()
	if instead != nil {
		end = *instead
	}
	c, err := s.endpointConn(ctx, rc, end, which == "target")
	if err != nil {
		return end, err
	}
	if c.Driver != side.Engine {
		return end, statusErr{400, fmt.Sprintf("%s is a %s connection, and this template needs %s as its %s", c.Name, engineName(c.Driver), engineName(side.Engine), which)}
	}
	return end, nil
}

// openTemplate opens a template's connections (or the ones given instead)
// and plans it on the source as it is now. The caller releases the route.
func (s *Server) openTemplate(ctx context.Context, rc *reqCtx, t *store.MigrationTemplate, source, target *endpointReq, opts *migrate.Options) (*route, *migrate.Plan, []migrate.Change, error) {
	views, err := s.templateViews(ctx, rc, t)
	if err != nil {
		return nil, nil, nil, err
	}
	src, err := s.templateSideFor(ctx, rc, &views[0], "source", views[0].Source, source)
	if err != nil {
		return nil, nil, nil, err
	}
	dst, err := s.templateSideFor(ctx, rc, &views[0], "target", views[0].Target, target)
	if err != nil {
		return nil, nil, nil, err
	}
	if sameScope(src, dst) {
		return nil, nil, nil, statusErr{400, "the source and the target are the same; choose another database or schema to copy into"}
	}
	var choices migrate.Choices
	if err := json.Unmarshal([]byte(t.Choices), &choices); err != nil {
		return nil, nil, nil, fmt.Errorf("the template cannot be read: %w", err)
	}
	if opts == nil {
		opts = &choices.Options
	}
	rt, err := s.openRoute(ctx, rc, src, dst)
	if err != nil {
		return nil, nil, nil, err
	}
	p, err := rt.plan(ctx, *opts)
	if err != nil {
		rt.release()
		return nil, nil, nil, err
	}
	return rt, p, choices.Apply(p, t.NewTables), nil
}

func (s *Server) planTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	var req struct {
		Source  *endpointReq     `json:"source"`
		Target  *endpointReq     `json:"target"`
		Options *migrate.Options `json:"options"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	t, err := s.templateFor(r.Context(), rc, r.PathValue("id"))
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	rt, p, changes, err := s.openTemplate(r.Context(), rc, t, req.Source, req.Target, req.Options)
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	defer rt.release()
	out := rt.reply(p)
	out["changes"] = changes
	writeJSON(w, 200, out)
}

// runTemplate starts a template without a review, when there is nothing to
// review: the source is as it was, no table on the target stops the run,
// and nothing needs confirming. Otherwise it says so with the code
// review_required, and nothing has started.
func (s *Server) runTemplate(w http.ResponseWriter, r *http.Request, rc *reqCtx) {
	ctx := r.Context()
	t, err := s.templateFor(ctx, rc, r.PathValue("id"))
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	v, err := s.templateViews(ctx, rc, t)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if v[0].CanRun {
		if err := s.canStart(rc.user.ID, targetKey(v[0].Target.endpoint())); err != nil {
			s.writeStatusErr(w, err)
			return
		}
	}
	rt, p, changes, err := s.openTemplate(ctx, rc, t, nil, nil, nil)
	if err != nil {
		s.writeStatusErr(w, err)
		return
	}
	review := func(reason, msg string) {
		rt.release()
		writeErrDetail(w, 409, "review_required", msg, map[string]any{"reason": reason})
	}
	if len(changes) > 0 {
		review("changed", "the source changed since the template was saved; review the plan first")
		return
	}
	for _, tp := range p.Tables {
		if tp.Include && tp.Exists && p.Options.Existing == "fail" {
			review("exists", tp.Target+" already exists on the target, and the template stops there; review the plan first")
			return
		}
	}
	jobID, err := s.launchMigration(ctx, rc, rt, p, "", t.ID)
	var ce confirmErr
	switch {
	case errors.As(err, &ce):
		review("confirm", "this migration needs confirming; review the plan first")
	case err != nil:
		rt.release()
		s.writeStatusErr(w, err)
	default:
		writeJSON(w, 202, map[string]any{"id": jobID})
	}
}

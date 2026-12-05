package asanatest

import (
	"encoding/json"
	"net/http"
	"slices"
)

func readData[T any](w http.ResponseWriter, r *http.Request) (*T, bool) {
	var body struct {
		Data *T `json:"data"`
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || d.Decode(&body) != nil || body.Data == nil {
		writeError(w, http.StatusBadRequest, "expected a JSON data object")
		return nil, false
	}
	return body.Data, true
}

func (s *Server) createTag(w http.ResponseWriter, r *http.Request) {
	data, ok := readData[struct{ Name, Workspace string }](w, r)
	if !ok {
		return
	}
	if data.Name == "" || !slices.ContainsFunc(s.m.workspaces, func(ws workspaceRec) bool { return ws.gid == data.Workspace }) {
		writeError(w, http.StatusBadRequest, "invalid workspace or name")
		return
	}
	tag := tagRec{s.m.gid(), data.Name, data.Workspace}
	s.m.tags = append(s.m.tags, tag)
	created(w, r, map[string]any{"gid": tag.gid, "name": tag.name, "workspace": ref(tag.workspace, "")})
}

func created(w http.ResponseWriter, r *http.Request, obj map[string]any) {
	writeJSON(w, http.StatusCreated, map[string]any{"data": project([]map[string]any{obj}, r.URL.Query().Get("opt_fields"))[0]})
}

func (s *Server) tagInWorkspace(gid, workspace string) bool {
	return slices.ContainsFunc(s.m.tags, func(t tagRec) bool { return t.gid == gid && t.workspace == workspace })
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	data, ok := readData[struct {
		Name, Notes, Workspace string
		Tags                   []string
		Memberships            []Placement
	}](w, r)
	if !ok {
		return
	}
	if data.Name == "" || len(data.Memberships) == 0 {
		writeError(w, http.StatusBadRequest, "expected a name and memberships")
		return
	}
	for _, m := range data.Memberships {
		p, sec := s.m.project(m.Project), s.m.sectionOf(m.Section)
		if p == nil || p.workspace != data.Workspace || sec == nil || sec.project != p.gid {
			writeError(w, http.StatusBadRequest, "invalid workspace, project or section")
			return
		}
	}
	for _, g := range data.Tags {
		if !s.tagInWorkspace(g, data.Workspace) {
			writeError(w, http.StatusBadRequest, "unknown tag in workspace")
			return
		}
	}
	task := s.addTask(TaskSpec{Name: data.Name, Notes: data.Notes, Workspace: data.Workspace, CreatedBy: s.UserGID, Tags: data.Tags, Placements: data.Memberships})
	created(w, r, s.m.taskJSON(task))
}

func (s *Server) completeTask(w http.ResponseWriter, r *http.Request) {
	data, ok := readData[struct{ Completed *bool }](w, r)
	if !ok {
		return
	}
	task := s.m.task(r.PathValue("gid"))
	if task == nil {
		writeError(w, http.StatusNotFound, "unknown task")
		return
	}
	if data.Completed == nil {
		writeError(w, http.StatusBadRequest, "missing completed")
		return
	}
	task.completed, task.modifiedAt = *data.Completed, s.m.tick()
	one(w, r, s.m.taskJSON(task))
}

func (s *Server) addToSection(w http.ResponseWriter, r *http.Request) {
	data, ok := readData[struct{ Task string }](w, r)
	if !ok {
		return
	}
	task, sec := s.m.task(data.Task), s.m.sectionOf(r.PathValue("gid"))
	if task == nil || sec == nil {
		writeError(w, http.StatusNotFound, "unknown section or task")
		return
	}
	idx := slices.IndexFunc(task.memberships, func(m membershipRec) bool { return m.project == sec.project })
	if idx < 0 {
		task.memberships = append(task.memberships, membershipRec{sec.project, sec.gid})
	} else {
		task.memberships[idx].section = sec.gid
	}
	task.modifiedAt = s.m.tick()
	one(w, r, nil)
}

func (s *Server) addTag(w http.ResponseWriter, r *http.Request)    { s.changeTag(w, r, true) }
func (s *Server) removeTag(w http.ResponseWriter, r *http.Request) { s.changeTag(w, r, false) }

func (s *Server) changeTag(w http.ResponseWriter, r *http.Request, add bool) {
	data, ok := readData[struct{ Tag string }](w, r)
	if !ok {
		return
	}
	task := s.m.task(r.PathValue("gid"))
	if task == nil || !s.tagInWorkspace(data.Tag, task.workspace) {
		writeError(w, http.StatusNotFound, "unknown task or tag")
		return
	}
	idx := slices.Index(task.tags, data.Tag)
	if add && idx < 0 {
		task.tags = append(task.tags, data.Tag)
	} else if !add && idx >= 0 {
		task.tags = slices.Delete(task.tags, idx, idx+1)
	}
	task.modifiedAt = s.m.tick()
	one(w, r, nil)
}

func (s *Server) createStory(w http.ResponseWriter, r *http.Request) {
	data, ok := readData[struct{ Text string }](w, r)
	if !ok {
		return
	}
	task := s.m.task(r.PathValue("gid"))
	if task == nil {
		writeError(w, http.StatusNotFound, "unknown task")
		return
	}
	st := storyRec{gid: s.m.gid(), task: task.gid, subtype: string(Comment), text: data.Text, createdBy: s.UserGID, createdAt: s.m.tick()}
	s.m.stories = append(s.m.stories, st)
	created(w, r, s.storyJSON(st))
}

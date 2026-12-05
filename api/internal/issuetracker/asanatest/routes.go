package asanatest

import (
	"net/http"
)

const prefix = "/api/1.0"

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.unmodelledRoute)
	mux.HandleFunc("GET "+prefix+"/users/me", s.usersMe)
	mux.HandleFunc("GET "+prefix+"/projects", s.listProjects)
	mux.HandleFunc("GET "+prefix+"/projects/{gid}", s.getProject)
	mux.HandleFunc("GET "+prefix+"/projects/{gid}/sections", s.listSections)
	mux.HandleFunc("GET "+prefix+"/tags", s.listTags)
	mux.HandleFunc("GET "+prefix+"/tags/{gid}/tasks", s.listTagTasks)
	mux.HandleFunc("GET "+prefix+"/tasks/{gid}", s.getTask)
	mux.HandleFunc("GET "+prefix+"/tasks/{gid}/stories", s.listStories)
	mux.HandleFunc("POST "+prefix+"/tasks", s.createTask)
	mux.HandleFunc("PUT "+prefix+"/tasks/{gid}", s.completeTask)
	mux.HandleFunc("POST "+prefix+"/sections/{gid}/addTask", s.addToSection)
	mux.HandleFunc("POST "+prefix+"/tags", s.createTag)
	mux.HandleFunc("POST "+prefix+"/tasks/{gid}/addTag", s.addTag)
	mux.HandleFunc("POST "+prefix+"/tasks/{gid}/removeTag", s.removeTag)
	mux.HandleFunc("POST "+prefix+"/tasks/{gid}/stories", s.createStory)
	return mux
}

func (s *Server) usersMe(w http.ResponseWriter, r *http.Request) {
	m := s.m
	var me userRec
	for _, u := range m.users {
		if u.gid == s.UserGID {
			me = u
		}
	}
	ws := []map[string]any{}
	for _, g := range m.userWorkspaces {
		for _, w := range m.workspaces {
			if w.gid == g {
				ws = append(ws, ref(w.gid, w.name))
			}
		}
	}
	one(w, r, map[string]any{"gid": me.gid, "name": me.name, "email": me.email, "workspaces": ws})
}

// workspaceParam checks the workspace query parameter names a workspace.
func (s *Server) workspaceParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	ws := r.URL.Query().Get("workspace")
	for _, x := range s.m.workspaces {
		if x.gid == ws {
			return ws, true
		}
	}
	writeError(w, http.StatusBadRequest, "workspace: Missing input")
	return "", false
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.workspaceParam(w, r)
	if !ok {
		return
	}
	var items []map[string]any
	for _, p := range s.m.projects {
		if p.workspace != ws || (r.URL.Query().Get("archived") == "false" && p.archived) {
			continue
		}
		items = append(items, projectJSON(s.m, p))
	}
	page(w, r, items)
}

func projectJSON(m *model, p projectRec) map[string]any {
	var ws any
	for _, x := range m.workspaces {
		if x.gid == p.workspace {
			ws = ref(x.gid, x.name)
		}
	}
	return map[string]any{"gid": p.gid, "name": p.name, "archived": p.archived, "workspace": ws}
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	p := s.m.project(r.PathValue("gid"))
	if p == nil {
		writeError(w, http.StatusNotFound, "project: Not a recognized ID")
		return
	}
	one(w, r, projectJSON(s.m, *p))
}

func (s *Server) listSections(w http.ResponseWriter, r *http.Request) {
	g := r.PathValue("gid")
	if s.m.project(g) == nil {
		writeError(w, http.StatusNotFound, "project: Not a recognized ID")
		return
	}
	var items []map[string]any
	for _, sec := range s.m.sections {
		if sec.project == g {
			items = append(items, ref(sec.gid, sec.name))
		}
	}
	page(w, r, items)
}

func (s *Server) listTags(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.workspaceParam(w, r)
	if !ok {
		return
	}
	var items []map[string]any
	for _, t := range s.m.tags {
		if t.workspace != ws {
			continue
		}
		var wref any
		for _, x := range s.m.workspaces {
			if x.gid == t.workspace {
				wref = ref(x.gid, x.name)
			}
		}
		items = append(items, map[string]any{"gid": t.gid, "name": t.name, "workspace": wref})
	}
	page(w, r, items)
}

func (s *Server) listTagTasks(w http.ResponseWriter, r *http.Request) {
	g := r.PathValue("gid")
	found := false
	for _, t := range s.m.tags {
		found = found || t.gid == g
	}
	if !found {
		writeError(w, http.StatusNotFound, "tag: Not a recognized ID")
		return
	}
	var items []map[string]any
	for _, t := range s.m.tasks {
		for _, tg := range t.tags {
			if tg == g {
				items = append(items, s.m.taskJSON(t))
			}
		}
	}
	page(w, r, items)
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	t := s.m.task(r.PathValue("gid"))
	if t == nil {
		writeError(w, http.StatusNotFound, "task: Not a recognized ID")
		return
	}
	one(w, r, s.m.taskJSON(t))
}

func (s *Server) listStories(w http.ResponseWriter, r *http.Request) {
	g := r.PathValue("gid")
	if s.m.task(g) == nil {
		writeError(w, http.StatusNotFound, "task: Not a recognized ID")
		return
	}
	var items []map[string]any
	for _, st := range s.m.stories {
		if st.task != g {
			continue
		}
		items = append(items, s.storyJSON(st))
	}
	page(w, r, items)
}

func (s *Server) storyJSON(st storyRec) map[string]any {
	var by any
	if st.createdBy != "" {
		by = ref(st.createdBy, s.m.userName(st.createdBy))
	}
	return map[string]any{
		"gid": st.gid, "resource_subtype": st.subtype, "text": st.text, "created_by": by,
		"created_at": st.createdAt.Format("2006-01-02T15:04:05.000Z"),
	}
}

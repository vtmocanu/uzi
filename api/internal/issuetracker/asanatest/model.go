package asanatest

import (
	"fmt"
	"slices"
	"time"
)

type userRec struct{ gid, name, email string }
type workspaceRec struct{ gid, name string }
type projectRec struct {
	gid, name, workspace string
	archived             bool
}
type sectionRec struct{ gid, name, project string }
type tagRec struct{ gid, name, workspace string }
type membershipRec struct{ project, section string }
type taskRec struct {
	gid, name, notes, workspace, permalink string
	subtype                                string
	completed                              bool
	modifiedAt                             time.Time
	createdBy                              string // a user gid, or "" for a task nobody created
	tags                                   []string
	memberships                            []membershipRec
}
type storyRec struct {
	gid, task, subtype, text, createdBy string
	createdAt                           time.Time
}

// model is the fake's data; every method is called with the server's lock held.
type model struct {
	next           int64
	users          []userRec
	workspaces     []workspaceRec
	projects       []projectRec
	sections       []sectionRec
	tags           []tagRec
	tasks          []*taskRec
	stories        []storyRec
	userWorkspaces []string
	clock          time.Time
}

func newModel() *model {
	return &model{next: 100, clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (m *model) gid() string {
	m.next++
	return fmt.Sprintf("%d", m.next)
}

// tick returns a strictly increasing timestamp, so ordering assertions are deterministic.
func (m *model) tick() time.Time {
	m.clock = m.clock.Add(time.Minute)
	return m.clock
}

func (m *model) addWorkspace(name string) string {
	g := m.gid()
	m.workspaces = append(m.workspaces, workspaceRec{g, name})
	return g
}

func (m *model) addUser(name, email string) string {
	g := m.gid()
	m.users = append(m.users, userRec{g, name, email})
	return g
}

func (m *model) task(gid string) *taskRec {
	for _, t := range m.tasks {
		if t.gid == gid {
			return t
		}
	}
	return nil
}

func (m *model) project(gid string) *projectRec {
	for i := range m.projects {
		if m.projects[i].gid == gid {
			return &m.projects[i]
		}
	}
	return nil
}

func (m *model) sectionOf(gid string) *sectionRec {
	for i := range m.sections {
		if m.sections[i].gid == gid {
			return &m.sections[i]
		}
	}
	return nil
}

func ref(gid, name string) map[string]any { return map[string]any{"gid": gid, "name": name} }

func (m *model) userName(gid string) string {
	for _, u := range m.users {
		if u.gid == gid {
			return u.name
		}
	}
	return ""
}

func (m *model) taskJSON(t *taskRec) map[string]any {
	var createdBy any
	if t.createdBy != "" {
		createdBy = ref(t.createdBy, m.userName(t.createdBy))
	}
	tags := []map[string]any{}
	for _, g := range t.tags {
		for _, tg := range m.tags {
			if tg.gid == g {
				tags = append(tags, ref(tg.gid, tg.name))
			}
		}
	}
	mems := []map[string]any{}
	for _, mb := range t.memberships {
		e := map[string]any{"project": nil, "section": nil}
		if p := m.project(mb.project); p != nil {
			e["project"] = ref(p.gid, p.name)
		}
		if s := m.sectionOf(mb.section); s != nil {
			e["section"] = ref(s.gid, s.name)
		}
		mems = append(mems, e)
	}
	var ws any
	for _, w := range m.workspaces {
		if w.gid == t.workspace {
			ws = ref(w.gid, w.name)
		}
	}
	obj := map[string]any{
		"gid": t.gid, "resource_type": "task", "name": t.name, "notes": t.notes, "completed": t.completed,
		"modified_at": t.modifiedAt.Format("2006-01-02T15:04:05.000Z"), "permalink_url": t.permalink,
		"created_by": createdBy, "workspace": ws, "tags": tags, "memberships": mems,
	}
	if t.subtype != "" {
		obj["resource_subtype"] = t.subtype
	}
	return obj
}

// The seeding API. Each method takes the server's lock.

// AddWorkspace adds a workspace the token's account does not belong to, for a test of the
// confinement to one workspace.
func (s *Server) AddWorkspace(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m.addWorkspace(name)
}

// SetUserWorkspaces sets the workspaces users/me reports, in order.
func (s *Server) SetUserWorkspaces(gids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m.userWorkspaces = slices.Clone(gids)
}

// AddProject adds a project to a workspace.
func (s *Server) AddProject(workspace, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.m.gid()
	s.m.projects = append(s.m.projects, projectRec{gid: g, name: name, workspace: workspace})
	return g
}

// ArchiveProject archives a project.
func (s *Server) ArchiveProject(project string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m.project(project).archived = true
}

// AddSection adds a section to a project. Two sections may share a name, as on Asana.
func (s *Server) AddSection(project, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.m.gid()
	s.m.sections = append(s.m.sections, sectionRec{g, name, project})
	return g
}

// AddTag adds a tag to a workspace. Two tags may share a name.
func (s *Server) AddTag(workspace, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.m.gid()
	s.m.tags = append(s.m.tags, tagRec{g, name, workspace})
	return g
}

// RenameTag changes a tag's name. Its gid and the tasks carrying it stay the same.
func (s *Server) RenameTag(tag, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.m.tags, func(t tagRec) bool { return t.gid == tag })
	if i < 0 {
		s.t.Fatalf("asanatest: no tag %s", tag)
	}
	s.m.tags[i].name = name
}

// Placement puts a task in a section of a project.
type Placement struct{ Project, Section string }

// TaskSpec describes a task to add. Placements make a multi-homed task.
type TaskSpec struct {
	Name, Notes string
	Workspace   string
	Completed   bool
	CreatedBy   string // a user gid; "" for no creator (a form, a rule)
	Tags        []string
	Placements  []Placement
	// Permalink overrides the permalink; empty builds one on the fake's host.
	Permalink string
}

// AddTask adds a task and returns its gid. Its modification time is later than every
// earlier change.
func (s *Server) AddTask(spec TaskSpec) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addTask(spec).gid
}

func (s *Server) addTask(spec TaskSpec) *taskRec {
	g := s.m.gid()
	t := &taskRec{
		gid: g, name: spec.Name, notes: spec.Notes, workspace: spec.Workspace, completed: spec.Completed, subtype: "default_task",
		createdBy: spec.CreatedBy, tags: slices.Clone(spec.Tags), modifiedAt: s.m.tick(), permalink: spec.Permalink,
	}
	for _, p := range spec.Placements {
		t.memberships = append(t.memberships, membershipRec{p.Project, p.Section})
	}
	if t.permalink == "" {
		project := "0"
		if len(spec.Placements) > 0 {
			project = spec.Placements[0].Project
		}
		t.permalink = fmt.Sprintf("%s/0/%s/%s", s.URL, project, g)
	}
	s.m.tasks = append(s.m.tasks, t)
	return t
}

func (s *Server) edit(task string, f func(*taskRec)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.m.task(task)
	if t == nil {
		s.t.Fatalf("asanatest: no task %s", task)
	}
	f(t)
	t.modifiedAt = s.m.tick()
}

// SetCompleted completes or reopens a task.
func (s *Server) SetCompleted(task string, completed bool) {
	s.edit(task, func(t *taskRec) { t.completed = completed })
}

// SetTaskSubtype changes the task's resource_subtype. An empty value omits the field.
func (s *Server) SetTaskSubtype(task, subtype string) {
	s.edit(task, func(t *taskRec) { t.subtype = subtype })
}

// MoveToSection moves the task within the section's project.
func (s *Server) MoveToSection(task, section string) {
	s.edit(task, func(t *taskRec) { t.place(s.m.sectionOf(section)) })
}

func (t *taskRec) place(sec *sectionRec) {
	for i, m := range t.memberships {
		if m.project == sec.project {
			t.memberships[i].section = sec.gid
			return
		}
	}
	t.memberships = append(t.memberships, membershipRec{sec.project, sec.gid})
}

// SetPermalink replaces a task's permalink.
func (s *Server) SetPermalink(task, link string) {
	s.edit(task, func(t *taskRec) { t.permalink = link })
}

// RemoveTag takes a tag off a task.
func (s *Server) RemoveTag(task, tag string) {
	s.edit(task, func(t *taskRec) { t.tags = slices.DeleteFunc(t.tags, func(g string) bool { return g == tag }) })
}

// AddTagTo puts a tag on a task.
func (s *Server) AddTagTo(task, tag string) {
	s.edit(task, func(t *taskRec) { t.tags = append(t.tags, tag) })
}

// RemoveFromProject takes a task out of a project.
func (s *Server) RemoveFromProject(task, project string) {
	s.edit(task, func(t *taskRec) {
		t.memberships = slices.DeleteFunc(t.memberships, func(m membershipRec) bool { return m.project == project })
	})
}

// StoryRole is the kind of a story.
type StoryRole string

// The story kinds the driver tells apart.
const (
	Comment StoryRole = "comment_added"
	System  StoryRole = "added_to_tag"
)

// AddStory adds a story to a task; createdBy "" is a story nobody created.
func (s *Server) AddStory(task string, role StoryRole, createdBy, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m.stories = append(s.m.stories, storyRec{gid: s.m.gid(), task: task, subtype: string(role), text: text, createdBy: createdBy, createdAt: s.m.tick()})
}

// TaskSection returns the task's section gid in project, or "" when absent.
func (s *Server) TaskSection(task, project string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.m.task(task); t != nil {
		for _, p := range t.memberships {
			if p.project == project {
				return p.section
			}
		}
	}
	return ""
}

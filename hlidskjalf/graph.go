package hlidskjalf

// The graph of what has been learned: projects, sessions, the learnings
// Haiku wrote down (learn.go), Claude Code's memory files
// (~/.claude/projects/<folder>/memory/*.md) and what they are about, joined
// by where each came from and what each names.

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Node is one thing in the graph. Kind is project, session, learning,
// memory, entity or file.
type Node struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Type    string `json:"type,omitempty"` // a learning's: fix, decision, gotcha or fact
	Label   string `json:"label"`
	Detail  string `json:"detail,omitempty"`
	Project string `json:"project,omitempty"`
	Session string `json:"session,omitempty"`
	At      int64  `json:"at,omitempty"`
}

// Edge joins two nodes. Kind is in, from, about, links, written or edited.
type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

// ProjectTotals is one project's sessions and learnings.
type ProjectTotals struct {
	Name      string `json:"name"`
	Sessions  int    `json:"sessions"`
	Learnings int    `json:"learnings"`
}

// Graph is GET /v1/graph.
type Graph struct {
	Projects []ProjectTotals `json:"projects"`
	Nodes    []Node          `json:"nodes"`
	Edges    []Edge          `json:"edges"`
	Learning LearnStatus     `json:"learning"`
}

// memory is one of Claude Code's memory files.
type memory struct {
	folder, file, name, description string
	links                           []string
}

var wikiLink = regexp.MustCompile(`\[\[([^\[\]|#]+)(?:[|#][^\[\]]*)?\]\]`)

// readMemories reads every memory file under projects.
func readMemories(projects string) []memory {
	paths, _ := filepath.Glob(filepath.Join(projects, "*", "memory", "*.md"))
	var out []memory
	for _, path := range paths {
		if strings.EqualFold(filepath.Base(path), "MEMORY.md") {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		m := memory{folder: filepath.Base(filepath.Dir(filepath.Dir(path))), file: path,
			name: strings.TrimSuffix(filepath.Base(path), ".md")}
		text := string(data)
		if rest, ok := strings.CutPrefix(text, "---\n"); ok {
			if front, body, found := strings.Cut(rest, "\n---"); found {
				scanner := bufio.NewScanner(strings.NewReader(front))
				for scanner.Scan() {
					key, value, _ := strings.Cut(scanner.Text(), ":")
					value = strings.Trim(strings.TrimSpace(value), `"'`)
					switch strings.TrimSpace(key) {
					case "name":
						if value != "" {
							m.name = value
						}
					case "description":
						m.description = value
					}
				}
				text = body
			}
		}
		for _, match := range wikiLink.FindAllStringSubmatch(text, -1) {
			m.links = append(m.links, strings.TrimSpace(match[1]))
		}
		out = append(out, m)
	}
	return out
}

// looksLikeFile is a name with a slash or a file extension.
func looksLikeFile(name string) bool {
	if strings.ContainsAny(name, " ") {
		return false
	}
	ext := filepath.Ext(name)
	return strings.Contains(name, "/") || (len(ext) > 1 && len(ext) <= 6 && ext != name)
}

type graphSession struct {
	id, cwd, folder, title, prompt string
	last                           int64
}

// Graph builds the graph, for one project or ("" ) all. roots are where
// projects are (ProjectOf); projects is Claude Code's folder.
func (s *Store) Graph(only string, roots []string, projects string) (Graph, error) {
	g := Graph{Projects: []ProjectTotals{}, Nodes: []Node{}, Edges: []Edge{}}
	var err error
	if g.Learning, err = s.LearnStatus(); err != nil {
		return g, err
	}

	// Sessions: yours, with a prompt.
	rows, err := s.db.Query(`SELECT s.id, s.cwd, s.project, s.title, s.last_at,
			COALESCE((SELECT text FROM prompts p WHERE p.session = s.id ORDER BY at LIMIT 1), '')
		FROM sessions s LEFT JOIN attributions a ON a.session = s.id
		WHERE ` + yours + ` AND EXISTS (SELECT 1 FROM prompts p WHERE p.session = s.id)`)
	if err != nil {
		return g, err
	}
	sessions := map[string]graphSession{}
	projectOf := map[string]string{}     // session → project
	folderProject := map[string]string{} // Claude Code's folder → project
	for rows.Next() {
		var gs graphSession
		if err := rows.Scan(&gs.id, &gs.cwd, &gs.folder, &gs.title, &gs.last, &gs.prompt); err != nil {
			rows.Close()
			return g, err
		}
		sessions[gs.id] = gs
		project := ProjectOf(gs.cwd, gs.folder, roots)
		projectOf[gs.id] = project
		if gs.folder != "" && gs.cwd != "" {
			folderProject[gs.folder] = project
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return g, err
	}
	in := func(project string) bool { return only == "" || project == only }

	seen := map[string]bool{}
	add := func(n Node) {
		if !seen[n.ID] {
			seen[n.ID] = true
			g.Nodes = append(g.Nodes, n)
		}
	}
	edge := func(from, to, kind string) { g.Edges = append(g.Edges, Edge{from, to, kind}) }
	totals := map[string]*ProjectTotals{}
	total := func(project string) *ProjectTotals {
		t := totals[project]
		if t == nil {
			t = &ProjectTotals{Name: project}
			totals[project] = t
		}
		return t
	}
	sessionNode := func(id string) string {
		gs := sessions[id]
		project := projectOf[id]
		label := gs.title
		if label == "" {
			label = oneLineClip(gs.prompt, 80)
		}
		add(Node{ID: "project:" + project, Kind: "project", Label: project})
		node := "session:" + id
		if !seen[node] {
			add(Node{ID: node, Kind: "session", Label: label, Project: project, At: gs.last})
			edge(node, "project:"+project, "in")
		}
		return node
	}
	for id := range sessions {
		total(projectOf[id]).Sessions++
	}

	// Files changed, by session: a file is shown when two sessions changed it
	// or a learning names it.
	rows, err = s.db.Query(`SELECT session, input FROM tools WHERE name IN ('Edit','Write','MultiEdit','NotebookEdit')`)
	if err != nil {
		return g, err
	}
	edits := map[string]map[string]bool{} // file → sessions
	for rows.Next() {
		var session, input string
		if err := rows.Scan(&session, &input); err != nil {
			rows.Close()
			return g, err
		}
		path := filePath(input)
		if _, ok := sessions[session]; !ok || path == "" || strings.Contains(path, "/.claude/") {
			continue
		}
		if edits[path] == nil {
			edits[path] = map[string]bool{}
		}
		edits[path][session] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return g, err
	}
	byBase := map[string][]string{} // base name → paths
	for path := range edits {
		byBase[strings.ToLower(filepath.Base(path))] = append(byBase[strings.ToLower(filepath.Base(path))], path)
	}
	// matchFile is the changed file a learning's name points at: one whose
	// path ends with the name, changed in the same project (by the
	// learning's own session, if it did).
	matchFile := func(name, session string) string {
		clean := strings.TrimPrefix(filepath.Clean(name), "./")
		project := projectOf[session]
		var best string
		for _, path := range byBase[strings.ToLower(filepath.Base(clean))] {
			if !strings.HasSuffix(strings.ToLower(path), strings.ToLower(clean)) {
				continue
			}
			if edits[path][session] {
				return path
			}
			for other := range edits[path] {
				if best == "" && projectOf[other] == project {
					best = path
				}
			}
		}
		return best
	}
	fileNode := func(path, project string) string {
		node := "file:" + path
		add(Node{ID: node, Kind: "file", Label: filepath.Base(path), Detail: path, Project: project})
		return node
	}
	named := map[string]bool{} // files a learning names

	// Learnings and what they are about.
	rows, err = s.db.Query(`SELECT l.id, l.session, l.at, l.type, l.text, COALESCE(group_concat(a.name, char(31)), '')
		FROM learnings l LEFT JOIN learning_about a ON a.learning = l.id GROUP BY l.id ORDER BY l.id`)
	if err != nil {
		return g, err
	}
	type learned struct {
		id, at        int64
		session, kind string
		text          string
		about         []string
	}
	var all []learned
	for rows.Next() {
		var l learned
		var about string
		if err := rows.Scan(&l.id, &l.session, &l.at, &l.kind, &l.text, &about); err != nil {
			rows.Close()
			return g, err
		}
		if about != "" {
			l.about = strings.Split(about, "\x1f")
		}
		all = append(all, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return g, err
	}
	for _, l := range all {
		if _, ok := sessions[l.session]; !ok {
			continue
		}
		project := projectOf[l.session]
		total(project).Learnings++
		if !in(project) {
			continue
		}
		node := "learning:" + strconv.FormatInt(l.id, 10)
		add(Node{ID: node, Kind: "learning", Type: l.kind, Label: l.text, Project: project, Session: l.session, At: l.at})
		edge(node, sessionNode(l.session), "from")
		for _, name := range l.about {
			if looksLikeFile(name) {
				if path := matchFile(name, l.session); path != "" {
					named[path] = true
					edge(node, fileNode(path, project), "about")
					continue
				}
			}
			key := strings.ToLower(name)
			add(Node{ID: "entity:" + key, Kind: "entity", Label: name})
			edge(node, "entity:"+key, "about")
		}
	}
	paths := make([]string, 0, len(edits))
	for path := range edits {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		if len(edits[path]) < 2 && !named[path] {
			continue
		}
		for session := range edits[path] {
			if project := projectOf[session]; in(project) {
				edge(sessionNode(session), fileNode(path, project), "edited")
			}
		}
	}

	// Memory files, the session that last wrote each, and their links.
	writers := map[string]string{} // memory file → session
	var writerAt = map[string]int64{}
	rows, err = s.db.Query(`SELECT session, input, started_at FROM tools WHERE name IN ('Edit','Write','MultiEdit') AND input LIKE '%/memory/%'`)
	if err != nil {
		return g, err
	}
	for rows.Next() {
		var session, input string
		var at int64
		if err := rows.Scan(&session, &input, &at); err != nil {
			rows.Close()
			return g, err
		}
		if path := filePath(input); path != "" && at >= writerAt[path] {
			if _, ok := sessions[session]; ok {
				writers[path], writerAt[path] = session, at
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return g, err
	}
	memories := readMemories(projects)
	memoryID := map[string]string{} // folder + name → node
	for _, m := range memories {
		project := folderProject[m.folder]
		if project == "" {
			project = ProjectOf("", m.folder, roots)
		}
		memoryID[m.folder+"\x00"+strings.ToLower(m.name)] = "memory:" + project + "/" + m.name
		memoryID[m.folder+"\x00"+strings.ToLower(strings.TrimSuffix(filepath.Base(m.file), ".md"))] = "memory:" + project + "/" + m.name
	}
	for _, m := range memories {
		project := folderProject[m.folder]
		if project == "" {
			project = ProjectOf("", m.folder, roots)
		}
		if !in(project) {
			continue
		}
		node := "memory:" + project + "/" + m.name
		writer := writers[filepath.Clean(m.file)]
		add(Node{ID: "project:" + project, Kind: "project", Label: project})
		add(Node{ID: node, Kind: "memory", Label: m.name, Detail: m.description, Project: project, Session: writer})
		edge(node, "project:"+project, "in")
		if writer != "" {
			edge(node, sessionNode(writer), "written")
		}
		for _, link := range m.links {
			if target, ok := memoryID[m.folder+"\x00"+strings.ToLower(link)]; ok && target != node {
				edge(node, target, "links")
			}
		}
	}

	// Edges only between nodes that are there (a linked memory in another project is not).
	kept := g.Edges[:0]
	have := map[string]bool{}
	for _, e := range g.Edges {
		key := e.From + "\x00" + e.To + "\x00" + e.Kind
		if seen[e.From] && seen[e.To] && !have[key] {
			have[key] = true
			kept = append(kept, e)
		}
	}
	g.Edges = kept
	// A stable order, so a graph with nothing new lays out the same again.
	sort.Slice(g.Nodes, func(i, j int) bool { return g.Nodes[i].ID < g.Nodes[j].ID })
	sort.Slice(g.Edges, func(i, j int) bool {
		a, b := g.Edges[i], g.Edges[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.To != b.To {
			return a.To < b.To
		}
		return a.Kind < b.Kind
	})
	for _, t := range totals {
		g.Projects = append(g.Projects, *t)
	}
	sort.Slice(g.Projects, func(i, j int) bool {
		if g.Projects[i].Learnings != g.Projects[j].Learnings {
			return g.Projects[i].Learnings > g.Projects[j].Learnings
		}
		return g.Projects[i].Name < g.Projects[j].Name
	})
	return g, nil
}

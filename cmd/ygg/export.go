package main

// `ygg export`: all of your Claude Code use from Hliðskjálf, one session per
// line of JSON, scrubbed or not as you choose. A dry run unless --apply.

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"yggdrasil/hlidskjalf"
	"yggdrasil/internal/call"
	"yggdrasil/internal/where"
)

// Scrub choices.
const (
	scrubNone     = "keep"
	scrubAll      = "all"
	scrubProjects = "projects"
)

// exportRoots is where projects are, as Sindri sees them.
func exportRoots() []string {
	if roots := os.Getenv("SINDRI_ROOTS"); roots != "" {
		return strings.Split(roots, ":")
	}
	home, _ := os.UserHomeDir()
	return []string{filepath.Join(home, "projects")}
}

// fetchExport reads every session from Hliðskjálf, a page at a time.
func fetchExport() ([]hlidskjalf.ExportSession, error) {
	client := call.New(usagePart, where.URL(usagePart), ownerToken(), 2*time.Minute)
	var all []hlidskjalf.ExportSession
	after := ""
	for {
		var page struct {
			Sessions []hlidskjalf.ExportSession `json:"sessions"`
			Next     string                     `json:"next"`
		}
		path := "/v1/export?limit=100"
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		if err := client.Do(context.Background(), "GET", path, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Sessions...)
		if page.Next == "" {
			return all, nil
		}
		after = page.Next
	}
}

// projectCount is one project's share of the export.
type projectCount struct {
	name              string
	sessions, prompts int
}

func countProjects(sessions []hlidskjalf.ExportSession) []projectCount {
	byName := map[string]*projectCount{}
	for _, s := range sessions {
		c := byName[s.Project]
		if c == nil {
			c = &projectCount{name: s.Project}
			byName[s.Project] = c
		}
		c.sessions++
		c.prompts += len(s.Prompts)
	}
	list := make([]projectCount, 0, len(byName))
	for _, c := range byName {
		list = append(list, *c)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].sessions != list[j].sessions {
			return list[i].sessions > list[j].sessions
		}
		return list[i].name < list[j].name
	})
	return list
}

// ask prints question and reads one line.
func ask(reader *bufio.Reader, question string) string {
	fmt.Fprint(out, question)
	answer, _ := reader.ReadString('\n')
	return strings.TrimSpace(answer)
}

func exportCommand(args []string) int {
	set := flag.NewFlagSet("export", flag.ContinueOnError)
	apply := set.Bool("apply", false, "write the file; without it nothing is written")
	scrub := set.String("scrub", "", "keep, all or projects; asked when left out")
	keepList := set.String("keep", "", "with --scrub projects: the projects kept whole, comma separated; asked when left out")
	path := set.String("out", "claude-export-"+now().Format("2006-01-02")+".jsonl", "the file to write")
	if _, err := flags(set, args); err != nil {
		return failed("export", err)
	}
	if *apply {
		fmt.Fprintln(out, "APPLYING")
	} else {
		fmt.Fprintln(out, "DRY RUN: nothing is written")
	}
	sessions, err := fetchExport()
	if err != nil {
		return failed("export", err)
	}
	roots := exportRoots()
	for i := range sessions {
		sessions[i].Project = hlidskjalf.ProjectOf(sessions[i].Cwd, sessions[i].Folder, roots)
	}
	projects := countProjects(sessions)
	fmt.Fprintf(out, "%d sessions in %d projects.\n", len(sessions), len(projects))

	reader := bufio.NewReader(in)
	mode := *scrub
	if mode == "" {
		fmt.Fprintln(out, "\nWhat should be scrubbed? Scrubbing takes out every text (prompts, replies, tool inputs,")
		fmt.Fprintln(out, "errors, titles), paths, branches and MCP names, and keeps times, models, tokens and tool timings.")
		fmt.Fprintln(out, "  1. Keep all")
		fmt.Fprintln(out, "  2. Scrub all")
		fmt.Fprintln(out, "  3. Scrub per project")
		switch ask(reader, "Choose 1, 2 or 3: ") {
		case "1":
			mode = scrubNone
		case "2":
			mode = scrubAll
		case "3":
			mode = scrubProjects
		default:
			fmt.Fprintln(out, "Called off.")
			return 0
		}
	}
	kept := map[string]bool{}
	switch mode {
	case scrubNone:
		for _, p := range projects {
			kept[p.name] = true
		}
	case scrubAll:
	case scrubProjects:
		if *keepList != "" {
			for _, name := range strings.Split(*keepList, ",") {
				kept[strings.TrimSpace(name)] = true
			}
			break
		}
		fmt.Fprintln(out, "\nFor each project: k keeps it whole, s (or Enter) scrubs it.")
		for _, p := range projects {
			if strings.HasPrefix(strings.ToLower(ask(reader, fmt.Sprintf("  %s (%d sessions, %d prompts) [k/S] ", p.name, p.sessions, p.prompts))), "k") {
				kept[p.name] = true
			}
		}
	default:
		return failed("export", fmt.Errorf("--scrub is keep, all or projects, not %q", mode))
	}

	aliases := &hlidskjalf.Aliases{}
	fmt.Fprintln(out)
	for _, p := range projects {
		state := "kept whole"
		if !kept[p.name] {
			state = "scrubbed, as " + aliases.For("project", p.name)
		}
		fmt.Fprintf(out, "  %-32s %4d sessions %5d prompts  %s\n", p.name, p.sessions, p.prompts, state)
	}
	if !*apply {
		fmt.Fprintf(out, "\nWould write %d sessions to %s.\n", len(sessions), *path)
		rerun := []string{"ygg export --apply", "--scrub " + mode}
		if mode == scrubProjects {
			names := make([]string, 0, len(kept))
			for name := range kept {
				names = append(names, name)
			}
			sort.Strings(names)
			rerun = append(rerun, "--keep '"+strings.Join(names, ",")+"'")
		}
		rerun = append(rerun, "--out '"+*path+"'")
		fmt.Fprintf(out, "To write it: %s\n", strings.Join(rerun, " "))
		return 0
	}

	file, err := os.OpenFile(*path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return failed("export", err)
	}
	writer := bufio.NewWriter(file)
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	for i := range sessions {
		if !kept[sessions[i].Project] {
			hlidskjalf.Scrub(&sessions[i], aliases)
		}
		if err := encoder.Encode(sessions[i]); err != nil {
			file.Close()
			return failed("export", err)
		}
	}
	if err := writer.Flush(); err != nil {
		file.Close()
		return failed("export", err)
	}
	if err := file.Close(); err != nil {
		return failed("export", err)
	}
	info, _ := os.Stat(*path)
	size := int64(0)
	if info != nil {
		size = info.Size()
	}
	fmt.Fprintf(out, "\nWrote %d sessions to %s (%.1f MB), one session per line.\n", len(sessions), *path, float64(size)/1e6)
	return 0
}

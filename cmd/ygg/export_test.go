package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func exportPage() map[string]any {
	session := func(id, cwd, prompt, reply string) map[string]any {
		return map[string]any{"id": id, "cwd": cwd, "branch": "main", "title": "A title", "caller": "you",
			"start": "2026-12-01T10:00:00Z", "end": "2026-12-01T10:05:00Z", "scrubbed": false,
			"prompts": []any{map[string]any{"id": "p-" + id, "at": "2026-12-01T10:00:00Z", "text": prompt, "calls": []any{
				map[string]any{"id": "m-" + id, "at": "2026-12-01T10:00:01Z", "model": "claude-opus-5-5", "output": 42, "reply": reply,
					"tools": []any{map[string]any{"id": "t-" + id, "name": "mcp__acme__lookup", "input": `{"q":"secret"}`, "start": "2026-12-01T10:00:02Z"}}},
			}}}}
	}
	return map[string]any{"GET /v1/export": map[string]any{"next": "", "sessions": []any{
		session("s1", "/home/me/projects/hobby", "make the game", "Made it."),
		session("s2", "/home/me/projects/.agent-worktrees/work-app/fix-a1b2", "the client's pricing", "Priced."),
		session("s3", "/home/me/projects/work-app", "more pricing", "Done."),
	}}}
}

func TestExportAsksPerProject(t *testing.T) {
	printed := capture(t)
	fake(t, "hlidskjalf", exportPage(), nil)
	t.Setenv("SINDRI_ROOTS", "/home/me/projects")
	in = strings.NewReader("3\nk\n\n")
	t.Cleanup(func() { in = nil })
	path := filepath.Join(t.TempDir(), "out.jsonl")

	if code := exportCommand([]string{"--out", path}); code != 0 {
		t.Fatal(code)
	}
	text := printed.String()
	for _, want := range []string{"3 sessions in 2 projects", "work-app (2 sessions, 2 prompts) [k/S]", "hobby (1 sessions, 1 prompts) [k/S]",
		"kept whole", "scrubbed, as project-1", "Wrote 3 sessions to " + path} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %q in\n%s", want, text)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "pricing") || strings.Contains(string(data), "make the game") {
		t.Fatalf("work-app kept, hobby scrubbed: %v\n%s", err, data)
	}
}

func TestExportWithFlagsScrubsWhatIsNotKept(t *testing.T) {
	printed := capture(t)
	fake(t, "hlidskjalf", exportPage(), nil)
	t.Setenv("SINDRI_ROOTS", "/home/me/projects")
	path := filepath.Join(t.TempDir(), "out.jsonl")

	if code := exportCommand([]string{"--scrub", "projects", "--keep", "hobby", "--out", path}); code != 0 {
		t.Fatal(code, printed.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || !strings.Contains(printed.String(), "Wrote 3 sessions") {
		t.Fatalf("%d lines\n%s", len(lines), printed)
	}
	if !strings.Contains(lines[0], "make the game") || !strings.Contains(lines[0], `"project":"hobby"`) {
		t.Fatalf("hobby is kept whole: %s", lines[0])
	}
	for _, line := range lines[1:] {
		for _, secret := range []string{"pricing", "Priced", "work-app", "acme", "secret", "A title", "/home/me"} {
			if strings.Contains(line, secret) {
				t.Fatalf("%q left in %s", secret, line)
			}
		}
		if !strings.Contains(line, `"scrubbed":true`) || !strings.Contains(line, `"output":42`) {
			t.Fatalf("scrubbed keeps the numbers: %s", line)
		}
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
}

func TestExportCallsOffOnAnUnknownChoice(t *testing.T) {
	printed := capture(t)
	fake(t, "hlidskjalf", exportPage(), nil)
	in = strings.NewReader("9\n")
	t.Cleanup(func() { in = nil })
	path := filepath.Join(t.TempDir(), "x.jsonl")
	if code := exportCommand([]string{"--out", path}); code != 0 || !strings.Contains(printed.String(), "Called off.") {
		t.Fatal(code, printed.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("called off, yet wrote %s", path)
	}
}

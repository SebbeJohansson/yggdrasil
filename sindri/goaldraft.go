package sindri

// POST /v1/goals/draft: a goal drafted from an answer in Ask, for the
// dashboard's "Make goal". It writes nothing; the caller creates the goal with
// POST /v1/goals. An answer that holds a ```goal block (see norn/goaldraft.go)
// gives its draft as written; otherwise the answer's "Goal:" / "Done when:"
// text is split into title and context.

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"yggdrasil/internal/part"
)

// GoalDraft is what the route answers.
type GoalDraft struct {
	Title   string   `json:"title"`
	Context string   `json:"context"`
	Repos   []string `json:"repos"`
	Source  string   `json:"source"`
	// Open is what the goal should settle and the person must decide; not stored.
	Open []string `json:"open"`
}

var (
	draftBlock   = regexp.MustCompile("(?s)```goal[ \\t]*\\r?\\n(.*?)```")
	openQuestion = regexp.MustCompile(`(?i)^\s*(?:\*\*)?open questions?(?:\*\*)?\s*:?\s*(.*)$`)
	goalHeading  = regexp.MustCompile(`(?im)^[>\s]*(?:\*\*)?goal(?:\*\*)?\s*:`)
	markup       = strings.NewReplacer("`", "", "*", "", "_", "", "#", "", ">", "")
	firstSpell   = regexp.MustCompile(`^(.+?[.!?])(\s|$)`)
)

// DraftGoal drafts a goal from an answer; nil when it has no words to make one of.
func DraftGoal(text, session string, repos []string) *GoalDraft {
	source := "ask"
	if session != "" {
		source = Clip("ask:"+session, 300)
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if blocks := draftBlock.FindAllStringSubmatch(text, -1); len(blocks) > 0 {
		var block struct {
			Title   string   `json:"title"`
			Repos   []string `json:"repos"`
			Context string   `json:"context"`
		}
		if json.Unmarshal([]byte(blocks[len(blocks)-1][1]), &block) == nil && strings.TrimSpace(block.Title) != "" {
			if block.Repos == nil {
				block.Repos = repos
			}
			return finish(&GoalDraft{Title: block.Title, Context: block.Context, Repos: block.Repos, Source: source})
		}
	}
	var open, kept []string
	for _, line := range strings.Split(text, "\n") {
		if m := openQuestion.FindStringSubmatch(line); m != nil {
			if strings.TrimSpace(m[1]) != "" {
				open = append(open, strings.TrimSpace(m[1]))
			}
			continue
		}
		kept = append(kept, line)
	}
	body := strings.TrimSpace(strings.Join(kept, "\n"))
	titleFrom := body
	if at := goalHeading.FindStringIndex(body); at != nil {
		body = strings.TrimSpace(body[at[0]:])
		titleFrom = strings.TrimSpace(regexp.MustCompile(`(?i)^[>\s]*(?:\*\*)?goal(?:\*\*)?\s*:\s*`).ReplaceAllString(body, ""))
	}
	plain := strings.Join(strings.Fields(markup.Replace(titleFrom)), " ")
	title := plain
	if m := firstSpell.FindStringSubmatch(plain); m != nil {
		title = m[1]
	}
	if title == "" {
		return nil
	}
	return finish(&GoalDraft{Title: title, Context: body, Repos: repos, Open: open, Source: source})
}

// finish fits a draft to what a goal allows.
func finish(d *GoalDraft) *GoalDraft {
	d.Title = strings.TrimSpace(d.Title)
	if r := []rune(d.Title); len(r) > 200 {
		d.Title = strings.TrimSpace(string(r[:199])) + "…"
	}
	d.Context = strings.TrimSpace(d.Context)
	if len(d.Context) > MaxGoalContext {
		d.Context = d.Context[:MaxGoalContext]
	}
	if d.Repos == nil {
		d.Repos = []string{}
	}
	if d.Open == nil {
		d.Open = []string{}
	}
	return d
}

func (w *Work) draftRoute(rw http.ResponseWriter, r *http.Request) {
	var body struct {
		Text      string   `json:"text"`
		Session   string   `json:"session"`
		MessageID int64    `json:"messageId"`
		Repos     []string `json:"repos"`
	}
	if err := part.Decode(r, &body); err != nil {
		part.Error(rw, http.StatusBadRequest, err.Error())
		return
	}
	draft := DraftGoal(body.Text, body.Session, body.Repos)
	if draft == nil {
		part.Error(rw, http.StatusUnprocessableEntity, "send `text` with something a goal can be made of")
		return
	}
	part.JSON(rw, http.StatusOK, draft)
}

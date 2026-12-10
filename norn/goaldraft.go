package norn

// Creating a goal from Ask. When you ask for a goal to be written, the agent
// that answers gets GoalGuide (how a goal is written for Yggdrasil) and ends
// its answer with a fenced ```goal block holding the draft as JSON.
// POST /v1/ask/goal reads that block out of an answer and files it as a goal
// in Sindri, so the dashboard can offer "Create goal" instead of a copy-paste.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"yggdrasil/internal/part"
)

// goalAsk is a message asking for a goal to be written or filed.
var goalAsk = regexp.MustCompile(`(?i)\bgoals?\b.*\b(write|create|draft|define|definition|make|add|file|turn)\b|\b(write|create|draft|define|definition|make|add|file|turn)\b.*\bgoals?\b`)

// GoalGuide is how a goal is written, given to the agent that writes it.
// docs/goals.md says the same for people.
const GoalGuide = `When asked for a goal, write it for Yggdrasil's Goals page, not as free text.
A goal is one outcome that a coding agent can finish and you can check, in one or a few of their repositories.
- title: one line, at most 200 characters, starting with a verb. What changes, not how.
- repos: the project names it touches, at most 6, from the list below. Leave it empty if unsure: the agents decide which repositories it belongs in.
- context: what the agents read. Use these sections in markdown:
  "Goal:" what to build or change, with the real names (files, settings, routes) found by looking, not guessed.
  "Done when:" two to four checks that can be seen to hold.
  "Open question:" only what only the person can decide. Leave it out if there is none.
  Do not write steps, estimates or phases. One outcome per goal: split two outcomes into two goals.
For a goal about Yggdrasil itself (a feature, a fix, how it looks):
- repos: one feature usually spans yggdrasil (the parts: Norn asks and chats, Sindri goals and agents; Go), my-widget (the dashboard and widgets; Nuxt and Tauri) and yggdrasil-mobile (the phone app). Name each one the feature shows up in, and leave one out when it only reads something that did not change. Where they meet, state the contract in the context (route, request and response shape, names), or ask for it to be written first.
- Pages in my-widget are app/pages/dashboard/*.vue, what they call is in app/utils/*.ts (the route-to-part table is app/utils/yggdrasil.ts), and the Ask page is chat.vue.
- "Done when" for a change that shows on screen includes "looked at in the browser at the size it is for"; for any change, "tests pass" and "README and TODO.md say what it does now".
End your answer with the draft in one fenced block, exactly:
` + "```goal\n" + `{"title": "...", "repos": ["..."], "context": "..."}
` + "```\n" + `The dashboard turns that block into a goal with one click, so write nothing in it that is not the goal.`

// GoalRules is GoalGuide with the repositories a goal may name.
func (n *Norn) GoalRules(ctx context.Context) string {
	projects := n.Sindri.Projects(ctx)
	if len(projects) == 0 {
		return GoalGuide
	}
	return GoalGuide + "\nTheir repositories: " + strings.Join(projects, ", ") + "."
}

// GoalDraft is a goal as written in an answer.
type GoalDraft struct {
	Title   string   `json:"title"`
	Repos   []string `json:"repos"`
	Context string   `json:"context"`
}

var goalBlock = regexp.MustCompile("(?s)```goal[ \\t]*\\r?\\n(.*?)```")

// DraftOf is the last goal block in an answer, or nil when it has none.
func DraftOf(answer string) *GoalDraft {
	blocks := goalBlock.FindAllStringSubmatch(answer, -1)
	if len(blocks) == 0 {
		return nil
	}
	var draft GoalDraft
	if json.Unmarshal([]byte(blocks[len(blocks)-1][1]), &draft) != nil {
		return nil
	}
	draft.Title = strings.TrimSpace(draft.Title)
	draft.Context = strings.TrimSpace(draft.Context)
	if draft.Title == "" {
		return nil
	}
	if draft.Repos == nil {
		draft.Repos = []string{}
	}
	return &draft
}

// goalRoute is POST /v1/ask/goal: {"text": an answer with a goal block, "session": its conversation}.
func (n *Norn) goalRoute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text    string `json:"text"`
		Session string `json:"session"`
	}
	if err := part.Decode(r, &body); err != nil {
		part.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	draft := DraftOf(body.Text)
	if draft == nil {
		part.Error(w, http.StatusUnprocessableEntity, "`text` has no ```goal block with a title")
		return
	}
	source := "ask"
	if sessionID.MatchString(body.Session) {
		source = "ask:" + body.Session
	}
	var goal json.RawMessage
	err := n.Sindri.call(r.Context(), http.MethodPost, "/v1/goals", map[string]any{
		"title": draft.Title, "repos": draft.Repos, "context": draft.Context, "source": source,
	}, &goal)
	if err != nil {
		var refused *SindriError
		if errors.As(err, &refused) && refused.Status >= 400 && refused.Status < 500 {
			part.Error(w, refused.Status, refused.Message)
			return
		}
		part.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	part.JSON(w, http.StatusCreated, map[string]any{"draft": draft, "goal": goal})
}

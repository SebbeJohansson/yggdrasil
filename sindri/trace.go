package sindri

// A Claude Code session as a trace, for the trace views (a goal's session, an
// Ask session): the transcript read into steps, so a client does not fetch and
// parse megabytes of JSONL.
//
//	GET /v1/sessions/claude/{id}/trace?dir=<cwd>&tail=<bytes>&since=<size>:<modified>
//
// Steps come oldest first. A tool call and its result are one step, so the
// time the tool took is on it. The owner only, as the transcript is.

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"yggdrasil/internal/part"
)

const (
	// traceSummaryMax and traceDetailMax bound the text on one step.
	traceSummaryMax = 160
	traceDetailMax  = 4000
)

// TraceStep is one thing that happened in a session. Times are epoch millis.
type TraceStep struct {
	At int64 `json:"at"`
	// Kind is prompt, text, thinking or tool.
	Kind string `json:"kind"`
	// Tool names the tool of a `tool` step.
	Tool    string `json:"tool,omitempty"`
	Summary string `json:"summary"`
	// Detail is the whole text, the tool's input, and its result.
	Detail string `json:"detail,omitempty"`
	Error  bool   `json:"error,omitempty"`
	// DurationMs is how long a tool took, when its result is in.
	DurationMs int64 `json:"durationMs,omitempty"`
	// Pending marks a tool call with no result yet.
	Pending bool `json:"pending,omitempty"`
	// Tokens is the output tokens of the assistant turn the step came from.
	Tokens int `json:"tokens,omitempty"`
	// Sidechain marks a step made by a sub-agent.
	Sidechain bool `json:"sidechain,omitempty"`
}

// Trace is a session's steps and what the file was when they were read.
type Trace struct {
	Size      int64       `json:"size"`
	Modified  int64       `json:"modified"`
	Steps     []TraceStep `json:"steps"`
	Unchanged bool        `json:"unchanged,omitempty"`
}

type traceLine struct {
	Type        string `json:"type"`
	IsMeta      bool   `json:"isMeta"`
	IsSidechain bool   `json:"isSidechain"`
	Timestamp   string `json:"timestamp"`
	Message     *struct {
		Content any `json:"content"`
		Usage   *struct {
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

func traceClip(text string, max int) string {
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > max {
		return string(runes[:max-1]) + "…"
	}
	return text
}

func oneLine(text string, max int) string {
	return traceClip(strings.Join(strings.Fields(text), " "), max)
}

// toolInputSummary picks the part of a tool's input that says what it did.
func toolInputSummary(input map[string]any) string {
	for _, key := range []string{"command", "file_path", "path", "pattern", "url", "query", "description", "prompt"} {
		if s, ok := input[key].(string); ok && s != "" {
			return oneLine(s, traceSummaryMax)
		}
	}
	return ""
}

// resultText is a tool result's content as text.
func resultText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, block := range c {
			if m, ok := block.(map[string]any); ok && m["type"] == "text" {
				text, _ := m["text"].(string)
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// ParseTrace reads transcript lines into steps. The first line is dropped
// when the text is a tail that starts inside it.
func ParseTrace(text string, tailed bool) []TraceStep {
	lines := strings.Split(text, "\n")
	if tailed && len(lines) > 0 {
		lines = lines[1:]
	}
	steps := []TraceStep{}
	open := map[string]int{} // tool_use id -> index in steps
	for _, raw := range lines {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var line traceLine
		if json.Unmarshal([]byte(raw), &line) != nil || line.Message == nil || line.IsMeta {
			continue
		}
		at := int64(0)
		if t, err := time.Parse(time.RFC3339Nano, line.Timestamp); err == nil {
			at = t.UnixMilli()
		}
		tokens := 0
		if line.Message.Usage != nil {
			tokens = line.Message.Usage.OutputTokens
		}
		if s, ok := line.Message.Content.(string); ok {
			if line.Type == "user" && strings.TrimSpace(s) != "" {
				steps = append(steps, TraceStep{At: at, Kind: "prompt", Summary: oneLine(s, traceSummaryMax), Detail: traceClip(s, traceDetailMax), Sidechain: line.IsSidechain})
			}
			continue
		}
		blocks, _ := line.Message.Content.([]any)
		for _, b := range blocks {
			block, _ := b.(map[string]any)
			switch block["type"] {
			case "text":
				text, _ := block["text"].(string)
				if strings.TrimSpace(text) == "" {
					continue
				}
				kind := "text"
				if line.Type == "user" {
					kind = "prompt"
				}
				steps = append(steps, TraceStep{At: at, Kind: kind, Summary: oneLine(text, traceSummaryMax), Detail: traceClip(text, traceDetailMax), Tokens: tokens, Sidechain: line.IsSidechain})
			case "thinking":
				text, _ := block["thinking"].(string)
				if strings.TrimSpace(text) == "" {
					continue
				}
				steps = append(steps, TraceStep{At: at, Kind: "thinking", Summary: oneLine(text, traceSummaryMax), Detail: traceClip(text, traceDetailMax), Tokens: tokens, Sidechain: line.IsSidechain})
			case "tool_use":
				name, _ := block["name"].(string)
				input, _ := block["input"].(map[string]any)
				detail, _ := json.MarshalIndent(input, "", "  ")
				id, _ := block["id"].(string)
				if id != "" {
					open[id] = len(steps)
				}
				steps = append(steps, TraceStep{At: at, Kind: "tool", Tool: name, Summary: toolInputSummary(input), Detail: traceClip(string(detail), traceDetailMax), Pending: true, Tokens: tokens, Sidechain: line.IsSidechain})
			case "tool_result":
				id, _ := block["tool_use_id"].(string)
				i, found := open[id]
				if !found {
					continue
				}
				delete(open, id)
				step := &steps[i]
				step.Pending = false
				step.Error, _ = block["is_error"].(bool)
				if at > step.At && step.At > 0 {
					step.DurationMs = at - step.At
				}
				if result := resultText(block["content"]); result != "" {
					step.Detail = traceClip(step.Detail+"\n\n→ "+result, traceDetailMax)
				}
			}
		}
	}
	return steps
}

func (s *Sindri) mountTrace(p *part.Part) {
	p.Handle("GET /v1/sessions/claude/{id}/trace", func(w http.ResponseWriter, r *http.Request) {
		if part.Caller(r) != part.Owner {
			part.Error(w, http.StatusForbidden, "only the owner may read a trace")
			return
		}
		if s.Sessions == nil || s.Sessions.Claude.ClaudeDir == "" {
			part.Error(w, http.StatusServiceUnavailable, "Claude Code's sessions are off here")
			return
		}
		id := r.PathValue("id")
		if !sessionID.MatchString(id) {
			part.Error(w, http.StatusBadRequest, "not a session id")
			return
		}
		tail := int64(TranscriptTail)
		if asked := r.URL.Query().Get("tail"); asked != "" {
			n, err := strconv.ParseInt(asked, 10, 64)
			if err != nil || n <= 0 {
				part.Error(w, http.StatusBadRequest, "`tail` must be a number of bytes")
				return
			}
			tail = min(n, TranscriptTailMax)
		}
		path, ok := findTranscript(filepath.Join(s.Sessions.Claude.ClaudeDir, "projects"), id, r.URL.Query().Get("dir"))
		if !ok {
			part.Error(w, http.StatusNotFound, "no transcript for that session here")
			return
		}
		if since := r.URL.Query().Get("since"); since != "" {
			if info, err := os.Stat(path); err == nil && since == strconv.FormatInt(info.Size(), 10)+":"+strconv.FormatInt(info.ModTime().UnixMilli(), 10) {
				part.JSON(w, http.StatusOK, Trace{Size: info.Size(), Modified: info.ModTime().UnixMilli(), Steps: []TraceStep{}, Unchanged: true})
				return
			}
		}
		transcript, err := readTranscript(path, tail)
		if errors.Is(err, os.ErrNotExist) {
			part.Error(w, http.StatusNotFound, "no transcript for that session here")
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		tailed := transcript.Size > tail
		part.JSON(w, http.StatusOK, Trace{Size: transcript.Size, Modified: transcript.Modified, Steps: ParseTrace(transcript.Text, tailed)})
	})
}

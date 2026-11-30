package norn

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"yggdrasil/internal/llm"
)

// turnsAfter waits until the conversation has `want` turns after `after`.
func turnsAfter(t *testing.T, n *Norn, session string, after int64, want int) []Turn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		turns, _ := n.Store.Chat(context.Background(), session, after, 100)
		if len(turns) >= want || time.Now().After(deadline) {
			return turns
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAsyncAskAnswersAtOnceAndTheAnswerLandsInTheConversation(t *testing.T) {
	release := make(chan struct{})
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Hi there"}}]}`))
	}))
	defer model.Close()
	n, p := newNorn(t)
	n.LLM = &llm.Client{PrimaryURL: model.URL + "/v1"}

	code, body := call(t, p, "POST", "/v1/ask", map[string]any{"question": "/local hello", "to": "norn", "session": "s-async", "async": true})
	if code != http.StatusAccepted {
		t.Fatalf("%d %v", code, body)
	}
	if got := body.(map[string]any)["session"]; got != "s-async" {
		t.Fatalf("session %v", got)
	}
	// Answered while the model is still thinking.
	close(release)
	turns := turnsAfter(t, n, "s-async", 0, 2)
	if len(turns) != 2 || turns[0].Role != "user" || turns[1].Content != "Hi there" {
		t.Fatalf("turns %+v", turns)
	}
}

func TestAsyncAskThatFailsSaysSoInTheConversation(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer model.Close()
	n, p := newNorn(t)
	n.LLM = &llm.Client{PrimaryURL: model.URL + "/v1"}

	code, body := call(t, p, "POST", "/v1/ask", map[string]any{"question": "/local hello", "to": "norn", "session": "s-fail", "async": true})
	if code != http.StatusAccepted {
		t.Fatalf("%d %v", code, body)
	}
	turns := turnsAfter(t, n, "s-fail", 0, 2)
	if len(turns) != 2 || turns[0].Content != "/local hello" || turns[1].Role != "assistant" {
		t.Fatalf("turns %+v", turns)
	}
}

func TestAskLocksKeepOneMessageAtATimePerConversation(t *testing.T) {
	var locks askLocks
	unlock := locks.lock("s1")
	other := locks.lock("s2") // another conversation does not wait
	other()
	got := make(chan struct{})
	go func() {
		defer locks.lock("s1")()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("the second message did not wait for the first")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	<-got
	if len(locks.locks) != 0 {
		t.Fatalf("locks left behind: %d", len(locks.locks))
	}
}

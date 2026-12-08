package norn

// POST /v1/ask with "async": the chat does not wait for routing and the
// model (14-25 s, longer while Sindri is busy) before it shows your message.
// Norn takes the message, answers 202 and works on it here; the answer, or
// why there is none, lands in the conversation like any other turn.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"yggdrasil/internal/timing"
)

// asyncLimit is how long a message taken with "async" may take in all.
const asyncLimit = 10 * time.Minute

// Accepted is POST /v1/ask's answer to "async": the conversation, and its
// newest turn before this message, so the caller knows which turns are new.
type Accepted struct {
	Session string `json:"session"`
	After   int64  `json:"after"`
}

// askLocks is one lock per conversation, dropped when nobody holds or waits for it.
type askLocks struct {
	mu    sync.Mutex
	locks map[string]*askLock
}

type askLock struct {
	sync.Mutex
	users int
}

// lock waits for the conversation's turn and returns its unlock.
func (l *askLocks) lock(session string) func() {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*askLock{}
	}
	held := l.locks[session]
	if held == nil {
		held = &askLock{}
		l.locks[session] = held
	}
	held.users++
	l.mu.Unlock()
	held.Lock()
	return func() {
		held.Unlock()
		l.mu.Lock()
		if held.users--; held.users == 0 {
			delete(l.locks, session)
		}
		l.mu.Unlock()
	}
}

// askLater answers a message taken with "async". A failure is written to the
// conversation, since nobody is waiting on the request to hear it.
func (n *Norn) askLater(request AskRequest) {
	defer n.askLocks.lock(request.Session)()
	ctx, cancel := context.WithTimeout(context.Background(), asyncLimit)
	defer cancel()
	failed := func(why string) {
		n.logf("ask in %s: %s", request.Session, why)
		label, via := "Norn", "error"
		_, _ = n.Store.AddTurn(ctx, request.Session, "user", request.Question, &label, nil, &via)
		_, _ = n.Store.AddTurn(ctx, request.Session, "assistant", "I could not answer that: "+strings.TrimSpace(why)+". Send it again to retry.", nil, nil, nil)
	}
	defer func() {
		if cause := recover(); cause != nil {
			failed(fmt.Sprint(cause))
		}
	}()
	ctx, _ = timing.Opened(ctx, n.Store.Timings)
	start := time.Now()
	response, err := n.Ask(ctx, request)
	endMessage(ctx, start, response, err)
	if err != nil {
		failed(err.Error())
	}
}

package timing

import (
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func recorder(t *testing.T) *Recorder {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	r, err := Open(db, "norn")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAnIDIsTheConversationAndTheTime(t *testing.T) {
	id := NewID("s-1", time.UnixMilli(1700000000123))
	if id != "s-1.1700000000123" || !Valid(id) {
		t.Fatalf("got %q", id)
	}
	session, at, ok := Split(id)
	if !ok || session != "s-1" || at != 1700000000123 {
		t.Fatalf("got %q %d %v", session, at, ok)
	}
	for _, bad := range []string{"", "s1", "s1.", ".123", "s 1.123", "s1.12a"} {
		if Valid(bad) {
			t.Errorf("%q passed", bad)
		}
	}
}

func TestStepsAreKeptForTheTimingOnTheContext(t *testing.T) {
	r := recorder(t)
	ctx, open := Opened(context.Background(), r)
	// Nothing is kept before the timing has a name.
	Begin(ctx, "too early").End(nil, "")
	ctx = Name(ctx, r, "s1.1")
	if open.ID != "s1.1" || ID(ctx) != "s1.1" {
		t.Fatalf("the open timing was not named: %q", open.ID)
	}
	Begin(ctx, "memory recall").End(nil, "2 of 5 memories")
	Begin(Detach(ctx), "shadow laya").End(errors.New("laya did not answer"), "")
	Begin(context.Background(), "untimed").End(nil, "")
	steps, err := r.Steps(context.Background(), "s1.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 || steps[0].Step != "memory recall" || !steps[0].OK || *steps[0].Detail != "2 of 5 memories" || steps[0].Part != "norn" {
		t.Fatalf("got %+v", steps)
	}
	if steps[1].OK || *steps[1].Error != "laya did not answer" {
		t.Fatalf("a failed step: %+v", steps[1])
	}
}

func TestAHeaderCarriesTheTiming(t *testing.T) {
	r := recorder(t)
	request := httptest.NewRequest("POST", "/v1/work/ask", nil)
	request.Header.Set(Header, "s1.5")
	if ID(FromRequest(request, r)) != "s1.5" {
		t.Fatalf("the header was not read")
	}
	if ID(FromRequest(request, nil)) != "" {
		t.Fatalf("a part that keeps no steps took a timing")
	}
	request.Header.Set(Header, "not a timing")
	if ID(FromRequest(request, r)) != "" {
		t.Fatalf("a malformed header was taken")
	}
	out := httptest.NewRequest("GET", "/", nil)
	Pass(With(context.Background(), r, "s1.5"), out)
	if out.Header.Get(Header) != "s1.5" {
		t.Fatalf("the header was not passed on")
	}
}

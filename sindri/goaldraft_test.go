package sindri

import "testing"

func TestDraftGoalFromABlockAndFromGoalText(t *testing.T) {
	d := DraftGoal("x\n```goal\n{\"title\": \"Store snapshots\", \"repos\": [\"svc-brand-api\"], \"context\": \"Goal: a\"}\n```", "s1", nil)
	if d == nil || d.Title != "Store snapshots" || d.Repos[0] != "svc-brand-api" || d.Source != "ask:s1" {
		t.Fatalf("block %+v", d)
	}
	d = DraftGoal("Use this as the goal:\n\n> **Goal:** Store snapshots in `Table Storage`. More.\n> **Done when:** it restarts.\n\nOpen question: drop the DB?", "", nil)
	if d == nil || d.Title != "Store snapshots in Table Storage." || len(d.Open) != 1 || d.Source != "ask" {
		t.Fatalf("text %+v", d)
	}
	if DraftGoal("  ", "", nil) != nil {
		t.Fatal("no words gave a draft")
	}
}

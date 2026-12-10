package norn

import "testing"

func TestDraftOfReadsTheLastGoalBlock(t *testing.T) {
	answer := "Use this:\n```goal\n{\"title\": \"Old\"}\n```\nBetter:\n```goal\n{\"title\": \" Store snapshots \", \"repos\": [\"svc-brand-api\"], \"context\": \"Goal: x\\n\\nDone when: y\"}\n```\n"
	d := DraftOf(answer)
	if d == nil || d.Title != "Store snapshots" || len(d.Repos) != 1 || d.Context != "Goal: x\n\nDone when: y" {
		t.Fatalf("draft %+v", d)
	}
}

func TestDraftOfNeedsATitle(t *testing.T) {
	for _, a := range []string{"no block", "```goal\nnot json\n```", "```goal\n{\"title\": \"\"}\n```"} {
		if DraftOf(a) != nil {
			t.Fatalf("%q gave a draft", a)
		}
	}
	if d := DraftOf("```goal\n{\"title\": \"A\"}\n```"); d == nil || d.Repos == nil {
		t.Fatal("repos should be an empty list")
	}
}

func TestGoalAskMatchesWritingAGoal(t *testing.T) {
	for _, q := range []string{"Can you please write a definition i can use for a goal?", "create a goal for this", "make this into a goal"} {
		if !goalAsk.MatchString(q) {
			t.Fatalf("%q should match", q)
		}
	}
	for _, q := range []string{"how are my goals going?", "what is the goal of the brand api"} {
		if goalAsk.MatchString(q) {
			t.Fatalf("%q should not match", q)
		}
	}
}

# Writing a goal

A goal is one outcome a coding agent can finish and you can check, in one or a few repositories. Its agents read the goal's title and context, so the context is where the quality comes from.

## Shape

- **Title:** one line, at most 200 characters, starting with a verb. What changes, not how.
- **Repos:** project names it touches (at most 6). Leave empty when unsure: the agents decide which repositories the goal belongs in.
- **Context** (markdown, at most 20,000 characters):
  - `Goal:` what to build or change, using real names (files, settings, routes) found by looking.
  - `Done when:` two to four checks that can be seen to hold.
  - `Open question:` only what the person alone can decide.
- No steps, estimates or phases. Two outcomes are two goals.

## Goals about Yggdrasil itself

A feature, a fix or how something looks. What is particular:

- **Repos.** One feature usually spans `yggdrasil` (the parts: Norn asks and chats, Sindri goals and agents; Go), `my-widget` (the dashboard and widgets; Nuxt and Tauri) and `yggdrasil-mobile` (the phone app). Name each one the feature shows up in, and leave it out when it only reads something that did not change. Where they meet, say the contract in the goal (route, request and response shape, names), or ask for it to be written first.
- **Where it lives in my-widget.** Pages are `app/pages/dashboard/*.vue`, what they call is in `app/utils/*.ts` (the route-to-part table is `app/utils/yggdrasil.ts`), and the Ask page is `chat.vue`.
- **Done when** for a change that shows on screen includes "looked at in the browser at the size it is for"; for any change, "tests pass" and "README and `TODO.md` say what it does now".
- **No steps.** Say what must be true, not which file to edit.

## From Ask

When you ask in Ask for a goal to be written ("write a goal for ...", "turn this into a goal"), Norn hands the question to the agent with this guide (`GoalGuide` in `norn/goaldraft.go`, plus your repository names). The agent ends its answer with a fenced block:

````
```goal
{"title": "...", "repos": ["..."], "context": "..."}
```
````

`POST /v1/ask/goal` with `{"text": <the answer>, "session": <its conversation>}` files the last such block as a goal in Sindri (`POST /v1/goals`, source `ask:<session>`) and answers `201 {"draft": {...}, "goal": {...}}`. `422` means the text has no goal block with a title; Sindri's own refusals (such as a title over 200 characters) are passed on.

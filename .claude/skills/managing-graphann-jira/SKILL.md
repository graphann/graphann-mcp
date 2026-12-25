---
name: managing-graphann-jira
description: Use when the operator asks for GraphANN work, reports a defect or asks for progress, when a GraphANN task starts, goes green, lands, is released, deployed, stalls or is blocked, when the next task must be picked, or when GraphANN docs for the team need an update. Jira project GRAPH on graphann.atlassian.net is the single source of truth for every GraphANN task, defect and fact about the state of the work, across graphann, graphann-operator, graphann-license, graphann-web, graphann-cloud and graphann-mcp. Covers the ticket template, labels, transitions, picking work with JQL, progress counts and the Confluence space GRAPHANN that must stay current. Not for Fibula (managing-fibula-jira) or the showlabel site.
---

# Managing GraphANN work in Jira and Confluence

Jira is the source of truth for what to do and for what is true now. A task, defect or decision that is not in a GRAPH ticket does not exist. Memory notes, ledgers and chat are working notes: when they disagree with Jira, Jira wins, and you fix the one that is wrong.

## Fixed values

| Item | Value |
|---|---|
| Site | `graphann.atlassian.net`, cloudId `ea135b6a-f490-4ffa-a531-cca0d9e2e1d2` |
| MCP server | `atlassian` at local scope, URL `https://mcp.atlassian.com/v2/mcp?account=graphann`, set in graphann, graphann-operator, graphann-license, graphann-web, graphann-cloud and graphann-mcp. The user-scope `atlassian` server is the showlabel site: never write GraphANN tickets there. Check with `getAccessibleAtlassianResources` (must list only `graphann.atlassian.net`). |
| Jira project | key `GRAPH`, id 10001, name "GRAPHANN" |
| Issue types | Epic, Task, Bug, Subtask (also Story, Feature, Request: do not use) |
| Statuses | To Do, In Progress, In Review, Done. No Blocked status: a blocked ticket stays in its status and gets the label `blocked` and a comment. |
| Transition ids | 11 To Do, 21 In Progress, 31 In Review, 41 Done |
| Link types | Blocks, Relates, Duplicate, Cloners |
| Date fields | Start date `customfield_10015`, Due date `duedate` (format `YYYY-MM-DD`). The Jira timeline draws a ticket only when both are set. |
| GitHub repositories | `graphann/graphann`, `graphann/graphann-operator`, `graphann/graphann-license`, `graphann/graphann-website` (graphann-web), `graphann/graphann-mcp`. graphann-cloud has no remote. |
| Confluence space | key `GRAPHANN`, id 36274179, homepage 36274292 |
| Tools | `createJiraIssue`, `editJiraIssue`, `transitionJiraIssue`, `searchJiraIssuesUsingJql`, `addOrEditJiraIssueComment`, `getJiraIssue`, `createIssueLink`, `getConfluenceContent`, `updateConfluenceContent`, `createConfluenceContent`. Load schemas with one ToolSearch `select:` call; find others with `discover`. |

GRAPH-4 to GRAPH-9 were written by the team before 2026-12-12. Do not rewrite them unless the operator asks. Comment on them when work touches them. GRAPH-6 to GRAPH-9 were rewritten on 2026-12-12 at the operator's request, with the original text kept verbatim in Context.

## Labels

Every ticket carries exactly one component label. An Epic that spans components carries each label it touches.

| Label | Scope |
|---|---|
| `graphann-core` | Server repo `graphann`: engine, cluster, embedding, licence client, Lean model |
| `graphann-operator` | Repo `graphann-operator`: the Kubernetes operator |
| `graphann-license` | Repo `graphann-license`: the licence service Worker, D1, panels |
| `graphann-web` | Repo `graphann-web`: the website |
| `graphann-cloud` | Repo `graphann-cloud` and the hosted instances (gotham, geo-intel, personal, test instances) |
| `graphann-mcp` | Repo `graphann-mcp`: the MCP stdio server that gives AI agents long-term memory in a GraphANN instance |

Optional extra labels: `defect`, `security`, `performance`, `lean`, `ops`, `docs`, `blocked`, `dropped`, `backfill` (tickets imported on 2026-12-12 from the six months of work before that date).

## Hierarchy

| Level | Use |
|---|---|
| Epic | One result a person can see, for example "Air-gapped licensing for operator installs". Never a technical layer. |
| Task | One landing: one branch or one tight run of commits, one gate, one merge to main. |
| Bug | A defect. Priority High when a user or a hosted instance sees it. |
| Subtask | A step inside a Task that must be tracked on its own (Lean model, kind proof, live roll). |

Every Task and Bug has an Epic, except a one-off defect. A request bigger than one landing is an Epic with one Task per landing, created before the first line of code, in landing order.

## Description template (every ticket)

Exactly these four `###` sections, in this order. Plain sentences, active voice, at most 25 words each, no contractions, no secrets, tokens, licence keys, customer email addresses or personal data.

```markdown
### Summary
<2 to 4 plain sentences: what is wanted or wrong, and who sees it. For a Done ticket: what was delivered.>

### Context
- <operator request with its date and exact words, or who found it and where>
- <observed fact with evidence: log line, metric, benchmark number with its doc path>
- <code fact: symbol and file, for example `membudget.Apply` (`internal/membudget/apply.go`)>
- <history: the commit or release since which it behaves so>
- For a Done ticket: the commits (`<sha7> <subject>`), the release, and the gate that ran.

### Acceptance criteria
- <checkable result for a user or the operator>
- <tests: good, bad and edge cases; the Lean model when a rule, constant or bound changes (graphann `.claude/rules/lean-proofs.md`)>
- <live step when one is needed: the command and its arguments>
- For a Done ticket: each criterion is a result that is now true, with the test or commit that shows it.

### Other information
- **Component:** <label>
- **Repository:** `<repo>` (`<branch>`)
- **Release:** <tag, or "not released">
- **PR:** <GitHub pull request URL, or "none (no GitHub remote)" for graphann-cloud>
- **Notes:** <dependencies as GRAPH keys, open questions, deferred minors>
```

## Writing standard (tickets and Confluence pages)

Every ticket and page is grounded, concise and straight to the point. A team member who has not seen the code must still understand what it is about and why it matters.

- **Grounded:** every fact has evidence you read in this session: a commit, a file and symbol, a command output, a doc path, a GRAPH key. A fact without evidence goes to Notes as an open question, with how to answer it. Never write a number from memory.
- **Concise:** lead with the point. Cut background that does not change what the reader does. Summary is 2 to 4 sentences, Context at most 6 bullets, one fact per bullet.
- **Context for a human:** say what the thing is and who it affects before the detail. Explain an internal term the first time, or link the page that explains it.
- **Simplified Technical English** (ASD-STE100, house rule `simplified-technical-english.md`): active voice, at most 25 words per sentence (20 in a procedure), one idea per sentence, simple tenses, `must` and `can` (never `should`, `shall`, `may`), no contractions, no semicolons, no phrasal verbs, no Latin abbreviations, noun clusters of 3 words at most, one term for one meaning, British spelling.

## Events and transitions

| Event | Jira action, in the same turn |
|---|---|
| Operator asks for something | Create the ticket (or Epic and Tasks). Quote the operator verbatim in Context. |
| Operator changes existing work | Edit the description of each affected ticket and comment with the quote and what changed. |
| Anyone finds a defect | Create a Bug, also when a subagent only mentions it. Link it to the Epic of the feature it breaks. |
| A need for new work appears (follow-up, deferred finding, missing test, owed step) | Create a To Do Task in the backlog under the right Epic, with its source in Context. |
| Work starts | Transition 21. Set Start date to today and Due date to the planned end. Comment: branch, worktree, plan or brief path. |
| A review or gate starts | Transition 31. Comment: gate command, log path, start time. |
| Gate red because of the change | Transition 21. Comment: failing test and log line. |
| Waits for the operator or an outside event | Add label `blocked`. Comment: what it waits for and who decides. Remove the label when it moves. |
| PR opened | Comment: the PR URL. Put it in Other information. |
| Lands on main | Transition 41 when complete, or stay 21 with what remains. Comment: the merged PR URL, the main commit and the range. Set Due date to the landing date. |
| Plan changes the end date | Update Due date and comment why. |
| Released or deployed | Comment: release tag, CI run, where it rolled (home cluster, CT, Worker version id) and the check that proved it. |
| Dropped | Transition 41, add label `dropped`, comment why and who decided. |

Never mark a ticket Done before its commit is on main through a merged PR, and before the PR URL is in a comment. A Done ticket has a Start date and a Due date. A change that must be live to be useful (operator, Worker, hosted instance) also needs its release or deploy comment before Done.

## Pull requests

Every Task and Bug lands on main through a GitHub pull request, so each Done ticket links to the reviewed change.

1. Name the branch `<type>/GRAPH-<n>-<topic>`, for example `fix/GRAPH-301-flush-race`.
2. Start the PR title with the key: `GRAPH-<n>: <conventional subject>`. Put `Refs: GRAPH-<n>` in the PR body and in each commit body.
3. Open the PR with `gh pr create` after the local gates pass. Comment the PR URL on the ticket.
4. Merge with `gh pr merge --merge`, or push the signed branch to main by fast-forward. GitHub then marks the PR merged. Never use `--rebase`: it drops the commit signatures.
5. graphann-cloud has no GitHub remote. Write `PR: none (no GitHub remote)` until it has one.

## Picking the next work

```
project = GRAPH AND issuetype in (Task, Bug, Subtask) AND status = "To Do" AND labels != blocked ORDER BY priority DESC, Rank ASC
```

- A High or Highest Bug goes before feature work.
- Rewrite a thin ticket into the four sections before you start it. Cite the key in every brief, branch name and commit body (`Refs: GRAPH-<n>`).
- Work on a backlog ticket when the operator asks, when it blocks the current work, or when it is a High Bug. Otherwise it waits.

## Progress counts

Every progress answer takes its numbers from JQL, not from memory. Use `searchResultMode: "count"`.

```
project = GRAPH AND statusCategory != Done AND labels = <component>
project = GRAPH AND status = "In Progress"
project = GRAPH AND labels = blocked AND statusCategory != Done
project = GRAPH AND issuetype = Bug AND statusCategory != Done
parent = GRAPH-<n>                         (Epic total)
parent = GRAPH-<n> AND statusCategory = Done
```

Report an Epic as `GRAPH-<n>: <done>/<total> on main`.

## Confluence space GRAPHANN

The space gives the team an overview without Jira access to every ticket. Pages link to each other and to the Jira tickets. Lists of work are live `jira` macros with a JQL query, so they never go stale. Prose sections are written by you and must be kept true.

| Page | Holds | Update when |
|---|---|---|
| GraphANN engineering (homepage) | What GraphANN is, the six components with links, live macros: open Epics, In Progress, Bugs, Done in the last 14 days | A component is added, or the summary of the product changes |
| Work status | One section per component: current focus, recent landings and releases (last 30 days), what is blocked, each with GRAPH keys; live macros per component | Every landing, release or deploy, and every new Epic |
| One page per component (`graphann-core`, `graphann-operator`, `graphann-license`, `graphann-web`, `graphann-cloud`, `graphann-mcp`) | Purpose, how it is built and released, where it runs, current version, key design decisions with their tickets, live macro for its label | A release, a deploy, a design decision, a new runbook |
| Licensing architecture | How licences, parent licences, sub-licences and the air-gapped chain fit together | A licensing change lands |
| How we track work | This skill's rules in team language: template, labels, statuses, JQL | The rules change |

Rules:
- Read the page as HTML (`getConfluenceContent`) before editing, keep its macros and links, and edit only the sections that changed.
- Every page uses full screen width: create and update pages with `contentWidth: "max"`, and give tables and `jira` macros `data-layout="full-width"`. Operator decision, 2026-12-12.
- Every claim on a page names its source ticket (GRAPH key) or its doc path. A version or deploy fact comes from a command you ran this session.
- After a landing, update the ticket first, then the Work status page, then the component page.
- Page ids: homepage 36274292, Work status 36274414, How we track work 36339714, Licensing architecture 36405291, graphann-core 36405249, graphann-operator 36372484, graphann-license 36405270, graphann-web 36274372, graphann-cloud 36274393, graphann-mcp 36634728. The homepage lists them too. Find a new page with `searchConfluence` (`space = GRAPHANN AND title = "<title>"`).
- Pages are live docs, except the homepage, which is a classic page: read it with `draft: true` to get its snapshot token before an update. Jira lists are `jira` extension macros (`data-extension-key="jira"`, `macroParams.jqlQuery`). Keep them when you edit.

## Common mistakes

| Mistake | Fix |
|---|---|
| Writing to the showlabel site | Check `getAccessibleAtlassianResources` lists `graphann.atlassian.net` before the first write of a session. |
| Recording a request only in chat, memory or a ledger | Create the ticket in the same turn. |
| Creating a ticket without a search | First search for two or three words of the fault, also in closed tickets: `project = GRAPH AND text ~ "<words>"`. If a ticket exists, comment there. |
| A one-line description | Fill the four sections with read evidence. |
| Done with no PR link or no dates | Comment the merged PR URL, set Start date and Due date, then transition. |
| Done on a green branch | In Review until the commit is on main; Done after the release or deploy comment when it must be live. |
| A status list typed into a page | Use a `jira` macro with JQL. |
| A subagent asked to update Jira | The coordinator writes Jira from the subagent reply, so one writer keeps the record consistent. |
| A report without keys | Name every ticket by its GRAPH key. |

# Jira and Confluence are kept current without being asked

Jira project `GRAPH` on `graphann.atlassian.net` is the source of truth for GraphANN work: what to do, and what is true now. This repository's component label is `graphann-mcp`. The full procedure is the skill `managing-graphann-jira`: load it before the first Jira or Confluence call of a session.

You do these steps yourself, in the same turn as the event. The operator does not remind you.

- **Before the first edit of a task:** find its ticket (`project = GRAPH AND text ~ "<topic>"`), or create one with the four-section template. Transition it to In Progress (21), set Start date and Due date, and comment the branch or worktree.
- **When you find a defect, a follow-up, a missing test or an owed step:** create a Bug or a To Do Task under its Epic. Do not leave it only in chat, a memory note or a ledger.
- **When a gate or review starts:** transition to In Review (31).
- **When the change lands on main:** it lands through a GitHub PR whose title starts with `GRAPH-<n>`. Comment the merged PR URL and the commit range, set Due date to the landing date, then transition to Done (41) when complete. If it must be released or deployed to be useful, comment the release tag, the CI run and where it rolled before Done.
- **When the operator decides or changes something:** edit the ticket description and comment the exact words.
- **After every landing, release or deploy:** update the Confluence space `GRAPHANN`, page "Work status" and the `graphann-mcp` component page. Keep their `jira` macros. Name the GRAPH key for each claim.
- **Before you end a turn that changed code or live state:** every ticket you touched has a comment that states its current state. Name tickets by key in your reply.

Write every ticket and page grounded, concise and straight to the point, in Simplified Technical English. A reader without the code must understand what it is about and why. The skill section "Writing standard" has the details.

Subagents have no duty to write Jira: the coordinating session writes Jira and Confluence from their reports. Put the ticket key in every subagent brief and in each commit body (`Refs: GRAPH-<n>`).

Use the `atlassian` MCP server of this repository (local scope, `?account=graphann`). It must list only `graphann.atlassian.net`. Never write GraphANN work to the showlabel site.

The skill is kept identical in graphann, graphann-operator, graphann-license, graphann-web, graphann-cloud and graphann-mcp. Edit the copy in `graphann` first, then copy it to the other five in the same session.

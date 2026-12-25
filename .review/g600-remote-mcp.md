# GRAPH-600: remote MCP for the memory tools. Result

Branch: `agent/g600-remote-mcp-cloud`, from main `8cdda89`. Not merged, no pull request, no tag. Design and threat model: `.review/g600-design.md`.

## What changed

| Criterion | Result |
|-----------|--------|
| 1. Remote transport | `-http <address>` serves `/mcp` with the seven tools over streamable HTTP. It is off by default. Files: `remote.go`, `credentials.go`, `main.go`. |
| 2. Credentials and tenants | A file maps the SHA-256 of a bearer token to a tenant and an index. A missing or wrong token gives 401. The limits and the `Origin` check are in place. |
| 3. Search and recall | `filter` (`kind`, `source`), `since`, `until`, `max_tokens`. They map to `metadata_filter` and `context_budget`. File: `narrow.go`. |
| 4. Stdio | No configuration change. `TestStdioToolListWithoutConfiguration` pins the tool list of the built binary. `TestOldArgumentFormsSendTheOldRequest` pins the GraphANN request of the old argument forms. |
| 5. README | See decision 7. |

`golang.org/x/time` moved from an indirect to a direct dependency, with the same version.

## How to run it

```sh
TOKEN=$(openssl rand -hex 32); printf %s "$TOKEN" | sha256sum
# put the hash in credentials.json:
# {"users":[{"tenant":"alice-claude","credentials":[{"token_sha256":"<hash>","index":"billing"}]}]}
graphann-mcp -url https://graphann.example.com -http 0.0.0.0:8443 -http-credentials credentials.json \
  -http-tls-cert cert.pem -http-tls-key key.pem
claude mcp add --transport http graphann-memory https://mcp.example.com:8443/mcp --header "Authorization: Bearer $TOKEN"
```

The README section "Remote mode over HTTPS" has all settings.

## Decisions

The design note has the reasons for decisions 1 to 6.

1. Stateless transport. The SDK serves the revision in force, 2026-07-28, over HTTP only in this mode, and that revision has no sessions. The bound on sessions is therefore a bound on requests in progress.
2. Static bearer tokens, not OAuth.
3. The MCP token is never sent to GraphANN. Each tenant can have its own GraphANN key file.
4. The credential selects the index too. A user has one token for each project.
5. Settings of one user stop the start in HTTP mode.
6. No contact with GraphANN at start in HTTP mode.
7. The README sentence of criterion 5 was already gone: commit `8001653` replaced it before this work. The README now also says directly that the server sends a key when one is set, and none otherwise.
8. No filter on tags. `$in` of GraphANN matches scalar stored values only, and `tags` is a list. A filter in this server would drop results after the cut to `k`, and look complete when it is not.
9. A call with a budget leaves out `group_by`, because GraphANN refuses the two together. This server merges the chunks of one memory. Recall with a budget also asks GraphANN to leave out replaced memories, so they do not use the budget.
10. The limits are constants, not settings: 1 MiB, 5 requests in a second with a burst of 50, 16 requests in progress for one tenant and 128 in total, 2 minutes for one request.
11. `Origin`: every value is refused unless the operator lists it. There are no CORS headers.

## Commands and results

| Command | Result |
|---------|--------|
| `go build ./...` | pass |
| `go vet ./...` | pass |
| `golangci-lint run` (2.14.0) | 0 issues |
| `govulncheck ./...` (v1.11.0) | No vulnerabilities found |
| `go test -race -count=1 ./...` | pass, 22 s. 7 tests are skipped: the live evaluations and probes, which need a GraphANN server. |
| `go mod tidy -diff` | no difference |

The repository has no proof rule of its own. The Lean rule that the Jira skill names belongs to the repository `graphann`.

### Mutations

Each mutation ran on a temporary copy, so the branch never held one. All 18 made at least one test fail.

| Area | Mutation | Test that failed (one of them) |
|------|----------|--------------------------------|
| Credential | comparison always true | `TestRemoteRefusesARequestWithoutAValidCredential` |
| Credential | comparison of empty slices | `TestKeyringLookup` |
| Credential | refusal replaced by the first user | `TestRemoteRefusesARequestWithoutAValidCredential` |
| Credential | short token accepted | `TestKeyringLookup` |
| Credential | several headers accepted | `TestBearerToken` |
| Tenant | every user gets the first tenant | `TestRemoteSeparatesTenants` |
| Tenant | one server for equal index names | `TestRemoteSeparatesTenants` |
| Tenant | one tenant in two entries | `TestParseCredentials` |
| Tenant | slug rule dropped | `TestParseCredentials` |
| Transport | `Origin` check dropped | `TestRemoteChecksTheOrigin` |
| Transport | clear-text rule dropped | `TestRemoteSettingsCheck` |
| Limits | rate, body, call time (3 mutations) | `TestRemoteBoundsTheRateOfEachTenant`, `TestRemoteBoundsTheBody`, `TestRemoteEndsALongRequest` |
| Narrowing | filter not sent, `group_by` kept, budget on the merged result, replaced rule (4 mutations) | `TestNarrowedSearchAndRecall`, `TestBudgetBoundsTheMergedResultOfTwoIndexes`, `TestReplacedMemoryDoesNotUseTheBudgetOfRecall` |

In the first run, the call-time mutation made its test hang. The test now has a client timeout and fails.

## Not verified

- **No live GraphANN.** The filter, window and budget follow the API file of `graphann-client-go` v0.20.0. The tests use a fake that follows the same text. A run against a real server is owed, for `metadata_filter` with `group_by` first.
- **Tenant separation inside GraphANN.** The tests prove what this server sends. They do not prove that GraphANN refuses a wrong tenant.
- **Constant time** rests on `crypto/subtle` and on the code. No timing was measured.
- **Two machines and a real proxy.** The tests use HTTPS on loopback, with the client of the Go MCP library. Claude Code and other hosted agents were not tried.
- **A client on an older MCP version that disconnects.** The SDK does not pass this on to the call, so the call can run until the 2-minute limit.

## Open risks

- A client that supports only OAuth cannot connect.
- A new credentials file, certificate or key needs a restart. A revoked token works until then.
- There is no limit on open connections, or on the rate of requests without a credential. Such a request ends before its body is read. A proxy in front can limit both.
- `-http-behind-tls-proxy` is a statement of the operator. The server cannot check it.
- An error of GraphANN can show its address to a user with a valid token.
- GraphANN needs its own access control. A client that reaches it directly passes none of these checks.
- A budget counts chunks before the merge, so a long memory can use budget with chunks that the result does not show.

## Owed

- **Jira and Confluence.** The rule of the repository asks for updates of GRAPH-600. This task forbids other connectors, so none was made. Owed: In Review, a comment with the branch, and a ticket for the live GraphANN check.

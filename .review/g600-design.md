# GRAPH-600: remote MCP for the memory tools. Design note

Date: 2026-12-24. Status: design, written before the code.

## Sources

- MCP specification 2026-07-28, read from the network: "Streamable HTTP", "Authorization" and "Versioning". `specification/latest` redirects to this version.
- `github.com/modelcontextprotocol/go-sdk` v1.9.1, the library that the repository uses.
- The OpenAPI file and `AGENTS.md` of `graphann-client-go` v0.20.0.

## Shape

One binary, two transports. Without `-http` the binary is the stdio server, as before. With `-http <address>` it serves one endpoint, `/mcp`.

```
hosted agent --HTTPS, bearer token--> graphann-mcp -http --HTTP(S)--> GraphANN
                                      token -> tenant, index, GraphANN key
```

## Assets and attackers

| Asset | Why it matters |
|-------|----------------|
| Memories of each user | Private project knowledge. |
| MCP bearer tokens | A token gives read, write and delete on the memories of one user. |
| GraphANN API keys | A key gives access to one tenant without this server. |
| The service | Agents of all users share it. |

| Attacker | Can do |
|----------|--------|
| Unknown network client | Send any request. Has no token. |
| Valid user | Has one good token, and tries to reach another tenant. |
| Web page in the browser of a user | Send cross-origin requests, or rebind a DNS name to a local address. |
| Network observer | Read or change traffic that is not encrypted. |
| Reader of the log or the credentials file | See what they hold. |

An operator of the host, and a client that can reach GraphANN directly, are out of scope. GraphANN must have its own access control.

## Threats and controls

| Threat | Control |
|--------|---------|
| No token, or a wrong one | 401 before the body is read. Exactly one `Authorization: Bearer` header is accepted. No query parameter is read. |
| Timing leak of a token | The server hashes the token with SHA-256 and compares it with every stored hash with `crypto/subtle`, with no early exit. |
| Theft of the credentials file | The file holds hashes, never tokens. A token under 32 characters never works, so a stored hash cannot be of a short word. |
| Secret in a log or an error | No log line, error or reply holds a token, a hash or a key. A bad value in the file is named by its position. |
| One user reads another tenant | The credentials file maps a token to a tenant. No tool argument, header, path or session id takes part. Each tenant has its own GraphANN client, `Memory` and MCP server. Two users with one tenant stop the start. |
| Session hijack | The transport is stateless, as in the 2026-07-28 revision. No session id is made or read. |
| DNS rebinding, cross-origin request | A request with an `Origin` that is not on the allow list gets 403. The list is empty by default. The `Host` check of the SDK stays on for a loopback listener, except behind a stated proxy. |
| Clear text on the network | A non-loopback address needs a certificate, or `-http-behind-tls-proxy`. Otherwise the start is refused. TLS 1.2 or later. |
| A large or slow request | Limits on body, headers, read time, write time and call time. |
| Too many requests | Rate and concurrent requests are limited for each user, and concurrent requests in total. One user cannot use the whole capacity. |
| Filter injection | The caller gives typed fields. The server builds the GraphANN operators. Unknown fields are refused. |

## Decisions

1. **Stateless transport.** The SDK speaks 2026-07-28 over HTTP only in stateless mode (`mcp/streamable.go`, `SupportsProtocolVersion`), and this revision removed sessions. Older clients still work: their `initialize` is answered with no session id. "Bound sessions" therefore means a bound on requests in progress, which includes a `subscriptions/listen` stream.
2. **Static bearer tokens, not OAuth.** Authorisation is optional in the specification. OAuth needs an authorisation server, which the product does not have here. A client that supports only OAuth cannot connect.
3. **The MCP token is not the GraphANN key.** The specification forbids passing a token through. The operator can give each tenant its own GraphANN key file.
4. **The index comes from the credential too.** A hosted agent has no git checkout. A user who has several projects gets one token for each index. Several tokens for one index allow rotation.
5. **Refuse mixed settings.** `GRAPHANN_API_KEY`, `GRAPHANN_TENANT` and `GRAPHANN_INDEX` describe one user. In HTTP mode they stop the start, so they are never silently ignored.
6. **Lazy bootstrap.** The first tool call of a tenant makes its bootstrap. A start does not create a tenant for a user who never connects.

## Search and recall

New optional arguments, equal on both tools:

| Argument | GraphANN field |
|----------|----------------|
| `filter.kind` (list), `filter.source` | `filter.metadata_filter`: `{"kind": {"$in": [...]}}`, `{"source": {"$eq": "..."}}` |
| `since`, `until` | `filter.metadata_filter.created_at`: `$gte`, and `$lte` or `$lt` |
| `max_tokens` | `context_budget.tokens`, 1 to 32768 |

- GraphANN has no operator that finds one entry in a list: `$in` matches scalar stored values only. `tags` is a list, so a tag filter is not offered.
- GraphANN refuses `context_budget` with `group_by`. A call with a budget leaves out `group_by`, and the server merges the chunks of one memory itself, as it does for old memories.
- A call can search two indexes. The budget applies to the merged result, not to each index.
- A memory in the prefix format has no metadata, so a filter or a window never returns it. The tool says so when a narrowed search finds nothing.
- A call without the new arguments sends the same GraphANN request as before.

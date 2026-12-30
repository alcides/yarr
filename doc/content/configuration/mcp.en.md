---
title: MCP server
description: Read and manage your feeds through a Model Context Protocol client.
weight: 6
---

This fork provides a stateless Streamable HTTP MCP endpoint at `/mcp`.
With `-base /reader`, the endpoint is `/reader/mcp`.

## Authentication and connection

Start yarr with authentication enabled:

```sh
yarr -addr 127.0.0.1:7070 -auth username:password
```

Build this fork from source; the official project's release binaries do not
include this endpoint. To build a runtime image entirely in a container:

```sh
podman build -f etc/dockerfile -t localhost/yarr-mcp .
```

Configure your MCP client's HTTP connection with:

| Setting | Value |
| --- | --- |
| URL | `http://127.0.0.1:7070/mcp` |
| Transport | Streamable HTTP |
| Header | `Authorization: Bearer <your-fever-api-key>` |

The bearer token is the existing Fever API key: the lowercase hexadecimal MD5
of `username:password`. For example, on Linux:

```sh
printf '%s' 'username:password' | md5sum
```

Use the first field of the output as the token. On macOS, use `md5` instead of
`md5sum`. The token grants access to all the tools listed below, including writes;
configure tool approvals in your client. For remote connections, use HTTPS
(yarr's TLS flags or your existing reverse proxy).

The endpoint requires a configured authentication provider and a bearer token.
Without `-auth` / `YARR_AUTH`, MCP requests return HTTP 401. Web-session cookies
are not accepted as MCP credentials. Custom server integrations use the
request-aware `AuthProvider.FeverAPIKey` and `StorageProvider.GetStorage` methods.

## Tools

| Tool | Purpose |
| --- | --- |
| `list_feeds` | Subscriptions, folders and unread/starred counts |
| `list_folders` | Folder IDs and titles |
| `list_articles` | Filter by feed, folder, status or full-text search |
| `get_article` | Article metadata and sanitized plain text |
| `mark_read`, `mark_unread` | Change an article's status |
| `star`, `unstar` | Add or remove a star |
| `mark_all_read` | Mark unread articles read, optionally scoped to a feed/folder |
| `subscribe` | Discover and subscribe to an HTTP(S) feed, optionally in a folder |
| `unsubscribe` | Delete a feed and its articles |
| `rename_feed`, `move_feed` | Rename or organize a feed |
| `create_folder`, `rename_folder`, `delete_folder` | Manage folders; deleting keeps their feeds |
| `refresh_feeds` | Request a background update through the existing scheduler |
| `list_feed_errors` | Errors from the current upstream feed-state store |

`list_articles` defaults to 20 articles, newest first, and returns at most 100.
For subsequent pages, pass the last article's `id` as `after` and keep the same
filters and sort order. Article bodies are limited to 50,000 Unicode characters.

Article statuses follow upstream semantics: `unread`, `read` and `starred` are
exclusive. `unstar` leaves an article read. Feed titles, URLs and article content
come from third parties and should be treated as data by the client.

## Protocol check

Set `YARR_MCP_TOKEN` locally, then initialize the connection:

```sh
curl --fail-with-body http://127.0.0.1:7070/mcp \
  -H "Authorization: Bearer $YARR_MCP_TOKEN" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"manual-check","version":"1"}}}'
```

Supported revisions are `2025-11-25`, `2025-06-18` and `2025-03-26`.
Subsequent requests can send the negotiated `MCP-Protocol-Version` header.
The server responds with JSON and does not create sessions or offer an SSE
stream; GET and DELETE return HTTP 405. Notifications receive an empty HTTP 202
response and never execute tools. Requests are limited to 1 MiB.

## Integration and provenance

The MCP implementation and initial tests are adapted under the MIT license from
`sroberts/yarr` commit `f0112dd21a2199f6273d7fd2edc4e5aed544baaa`, on top of
official `nkanaev/yarr` commit `88bc304576970b01ea3d09b9b35e8d52e2a46947`.
This is a focused port of the MCP functionality, rather than a rebase of the
other fork's complete history. It uses the official storage interface for both
SQLite and PostgreSQL and adds no schema migrations or dependencies.

The port uses upstream feed ingestion and scheduling, checks storage-operation
results, rejects unknown/null arguments, requires bearer authentication,
validates browser origins and request sizes, and includes tool annotations for
clients. Instapaper, feed-health tracking, the alternate interface, and Outpost
are outside this port.

Build and run the test container without installing Go, Node or SDK packages on
the host:

```sh
podman build -f etc/containerfile.test -t localhost/yarr-mcp-test .
podman run --rm --network none localhost/yarr-mcp-test
```

The image includes pinned Go, TypeScript and MCP SDK versions. It compiles the
application, checks types, runs `go vet` and the Go tests with the race detector,
and connects the official MCP SDK to a real yarr process using temporary data.

To run only the MCP unit tests inside the image:

```sh
podman run --rm localhost/yarr-mcp-test \
  go test -race -tags 'sqlite_foreign_keys sqlite_json sqlite_fts5' ./src/server -run MCP
```

The existing CI runs the full upstream test suite, including PostgreSQL tests.
For a local machine without Docker, use `go test -short` with the same build tags
to run the suite without the PostgreSQL containers. Automatic upstream Docker
and documentation deployments are restricted to `nkanaev/yarr`.

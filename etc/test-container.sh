#!/bin/sh
set -eu

/opt/mcp-client/node_modules/.bin/tsc --noEmit
go vet -tags 'sqlite_foreign_keys sqlite_json sqlite_fts5' ./...
go test -short -race -count=1 -tags 'sqlite_foreign_keys sqlite_json sqlite_fts5' ./...
node etc/mcp-smoke.mjs

// Real HTTP interoperability check using the official MCP TypeScript SDK.
// Run in etc/containerfile.test; all data and credentials are temporary.
import assert from "node:assert/strict";
import { createHash, randomUUID } from "node:crypto";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, rm } from "node:fs/promises";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { Client } from "/opt/mcp-client/node_modules/@modelcontextprotocol/sdk/dist/esm/client/index.js";
import { StreamableHTTPClientTransport } from "/opt/mcp-client/node_modules/@modelcontextprotocol/sdk/dist/esm/client/streamableHttp.js";

const directory = await mkdtemp(join(tmpdir(), "yarr-mcp-"));
const credentials = `mcp-test:${randomUUID()}`;
const token = createHash("md5").update(credentials).digest("hex");
let processLog = "";
let server;
const client = new Client({ name: "yarr-container-test", version: "1" });
const feed = createServer((request, response) => {
  if (request.url !== "/feed") {
    response.writeHead(404).end();
    return;
  }
  response.setHeader("Content-Type", "application/rss+xml");
  response.end(`<?xml version="1.0"?><rss version="2.0"><channel>
    <title>MCP fixture</title><link>http://127.0.0.1:${feed.address().port}/</link>
    <description>Temporary integration fixture</description>
    <item><guid>article-1</guid><title>Container test article</title>
      <link>http://127.0.0.1:${feed.address().port}/article</link>
      <description><![CDATA[<p>RSS content through the official MCP client.</p>]]></description>
      <pubDate>Mon, 28 Dec 2026 10:00:00 GMT</pubDate></item>
    </channel></rss>`);
});

async function call(name, args = {}) {
  const result = await client.callTool({ name, arguments: args });
  assert.equal(result.isError, false, JSON.stringify(result));
  return result.content.map(part => part.text ?? "").join("\n");
}

try {
  feed.listen(0, "127.0.0.1");
  await once(feed, "listening");
  const reservation = createServer();
  reservation.listen(0, "127.0.0.1");
  await once(reservation, "listening");
  const port = reservation.address().port;
  await new Promise(resolve => reservation.close(resolve));

  server = spawn("./out/yarr", ["-addr", `127.0.0.1:${port}`, "-db", join(directory, "yarr.db"), "-auth", credentials, "-base", "/reader"], { stdio: ["ignore", "pipe", "pipe"] });
  server.stdout.on("data", data => { processLog += data; });
  server.stderr.on("data", data => { processLog += data; });
  const url = new URL(`http://127.0.0.1:${port}/reader/mcp`);
  let ready = false;
  for (let attempt = 0; attempt < 100; attempt++) {
    if (server.exitCode !== null) throw new Error(`yarr exited: ${processLog}`);
    try { ready = (await fetch(url)).status === 405; } catch {}
    if (ready) break;
    await delay(50);
  }
  assert.ok(ready, `yarr did not start: ${processLog}`);
  assert.equal((await fetch(url, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "ping" }) })).status, 401);

  await client.connect(new StreamableHTTPClientTransport(url, {
    requestInit: { headers: { Authorization: `Bearer ${token}` } },
  }));
  const tools = await client.listTools();
  assert.equal(tools.tools.length, 18);
  assert.equal(tools.tools.find(tool => tool.name === "list_articles").annotations.readOnlyHint, true);
  assert.equal(tools.tools.find(tool => tool.name === "unsubscribe").annotations.destructiveHint, true);

  const folder = await call("create_folder", { title: "MCP test" });
  const folderID = Number(folder.match(/created folder (\d+)/)[1]);
  const subscription = await call("subscribe", { url: `http://127.0.0.1:${feed.address().port}/feed`, folder_id: folderID });
  const feedID = Number(subscription.match(/subscribed to feed (\d+)/)[1]);
  const articles = await call("list_articles", { feed_id: feedID, status: "unread" });
  assert.match(articles, /Container test article/);
  const articleID = Number(articles.match(/\[(\d+)\]/)[1]);
  assert.match(await call("get_article", { id: articleID }), /RSS content through the official MCP client/);
  await call("star", { id: articleID });
  assert.match(await call("list_articles", { status: "starred" }), /Container test article/);
  await call("mark_unread", { id: articleID });
  await call("mark_all_read", { folder_id: folderID });
  assert.equal(await call("list_articles", { status: "unread" }), "no articles match");
  await call("rename_feed", { feed_id: feedID, title: "Renamed fixture" });
  assert.match(await call("list_feeds"), /Renamed fixture/);
  await call("move_feed", { feed_id: feedID });
  await call("delete_folder", { folder_id: folderID });
  await call("unsubscribe", { feed_id: feedID });
  assert.equal(await call("list_feeds"), "no feeds subscribed");
  console.log("MCP SDK integration passed: 18 tools, authentication, base path, RSS ingestion, article states and library lifecycle.");
} catch (error) {
  console.error(processLog);
  throw error;
} finally {
  await client.close().catch(() => {});
  if (server && server.exitCode === null) {
    const exited = once(server, "exit");
    server.kill("SIGTERM");
    await exited;
  }
  await new Promise(resolve => feed.close(resolve));
  await rm(directory, { recursive: true, force: true });
}

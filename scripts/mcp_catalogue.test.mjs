import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import { mcpCatalogueTools } from "../web/src/lib/mcp-catalogue.mjs";

const manifest = JSON.parse(
  readFileSync(new URL("../landing/api/mcp-tools.json", import.meta.url), "utf8"),
);

test("reads all tools from the exact committed inventory", () => {
  const tools = mcpCatalogueTools(manifest);
  assert.equal(tools.length, manifest.toolCount);
  assert.ok(tools.length > 0);
  assert.ok(tools.some((tool) => tool.name === "status"));
  assert.equal(new Set(tools.map((tool) => tool.name)).size, tools.length);
});

test("keeps serving the legacy array format", () => {
  const rows = [{ name: "status", description: "Current status", inputSchema: { type: "object" } }];
  assert.deepEqual(mcpCatalogueTools(rows), rows);
});

test("fails explicitly instead of exporting empty or invalid tool routes", () => {
  for (const value of [null, {}, [], { tools: [] }, { tools: {} }, { tools: [null] }, [{ name: "" }]]) {
    assert.throws(() => mcpCatalogueTools(value), /mcp-tools\.json/);
  }
});

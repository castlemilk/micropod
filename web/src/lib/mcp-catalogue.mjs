/**
 * Accept the current manifest envelope and legacy bare tools/list arrays.
 * An unusable inventory must stop the export rather than publish empty routes.
 * @param {unknown} value
 * @returns {{ name: string, description?: string, inputSchema?: Record<string, unknown> }[]}
 */
export function mcpCatalogueTools(value) {
  const rows = Array.isArray(value)
    ? value
    : value != null && typeof value === "object" && "tools" in value
      ? value.tools
      : null;
  if (!Array.isArray(rows) || rows.length === 0 ||
      rows.some((row) => typeof row?.name !== "string" || !row.name.trim())) {
    throw new Error("mcp-tools.json must contain a non-empty array of named tools.");
  }
  return rows;
}

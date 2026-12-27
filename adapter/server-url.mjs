// Which ParallelPreview server this adapter talks to: the hosted one, or your own (`docker compose up`) when
// PARALLELPREVIEW_URL holds its address, such as http://localhost:7373.
const own = (env) => String(env.PARALLELPREVIEW_URL || "").trim().replace(/\/+$/, "");

export const mcpUrlOf = (env = process.env) => env.PARALLELSANDBOX_MCP_URL || (own(env) ? `${own(env)}/mcp` : "https://mcp.parallelpreview.com/mcp");
export const apiUrlOf = (env = process.env) => (env.PARALLELSANDBOX_API_URL || own(env) || "https://api.parallelpreview.com").replace(/\/+$/, "");

// The address `install --server` takes: http or https, without a path. Anything else is an error that says what it takes.
export function serverAddress(value) {
  let url;
  try { url = new URL(value); } catch { /* said below */ }
  if (!url || !/^https?:$/.test(url.protocol) || url.pathname !== "/" || url.search || url.hash || url.username) throw new Error("--server takes the address your own server prints when it starts, such as http://localhost:7373");
  return url.origin;
}

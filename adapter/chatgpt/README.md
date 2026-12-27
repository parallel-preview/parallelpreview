# ParallelPreview for ChatGPT and Codex

ParallelPreview puts the versions your AI hands over in one row on the web, nothing to install: open one, use it like a
real user, talk and circle what's wrong, and the AI makes the next one. That's how you iterate fast on your user
experience. Versions from tasks your AI runs at once all land there, and you can pass one waiting for you to someone
else to try.

This plugin bundles the ParallelPreview remote MCP server with its skill. The skill is not written here: its only
source is the adapter's `skills/parallelpreview/` (`../skills/parallelpreview/` from this folder), which the packager copies into the ZIP.

Sign in to your own ParallelPreview account with OAuth. No additional server, Node installation or API key is needed.
Building and checking versions uses credits in your connected account. The plugin's public listing, starter prompts,
instructions and documentation are in English for a worldwide audience.

## Connect in ChatGPT developer mode

1. In ChatGPT, open **Settings → Security and login** and enable **Developer
   mode**. Availability depends on your account and workspace policy.
2. Open [ChatGPT Plugins](https://chatgpt.com/plugins) and select the plus button.
3. Use the name **ParallelPreview**, the MCP URL in `mcp.json`
   (`https://mcp.parallelpreview.com/mcp`), and **OAuth** authentication.
4. Sign in to ParallelPreview and authorize the connection. The server supports
   dynamic client registration and OAuth discovery; compatible clients do not
   need a manually entered client secret.
5. Enable the connection in a new conversation and ask:
   **Build a to-do web app with ParallelPreview and hand me a version to try.**

This connects the MCP tools. Install the complete package to include its skill
and branding.

## Install the local development package

Run the packager first (below): it also writes the unpacked plugin to
`dist/parallelpreview/`. The workspace marketplace at `.agents/plugins/marketplace.json`
is registered as **ParallelPreview Local** and installs that folder. Restart the
desktop app, select that source in the Plugins Directory, install **ParallelPreview**, and complete OAuth sign-in. Test in a new conversation. Local sources are
for desktop development; public distribution uses the official submission portal
below.

## Build the public plugin ZIP

From this package directory:

```bash
python3 scripts/package_plugin.py
```

The output is `dist/parallelpreview-<version>.zip` and the same files unpacked in
`dist/parallelpreview/`. The ZIP's root contains `plugin.json`, `mcp.json`, the brand
icon, the skill (`skills/parallelpreview/SKILL.md` and `reference.md` from the adapter,
with `agents/openai.yaml` from here) and the MIT license. The packager only includes
declared plugin components, so workspace configuration and unrelated project files
stay outside the archive. Keep reviewer credentials and other secrets out of the
public package.

The manifest `name`, the `mcp.json` server key and the skill's MCP dependency are
`parallelpreview`. Register the public plugin under that identifier.

## Public submission

Use [OpenAI Plugins](https://platform.openai.com/plugins) to upload the ZIP under
the product's verified developer identity. Connect the production MCP endpoint
with OAuth, complete the domain challenge shown in the portal, resolve scan
findings, and provide a dedicated reviewer account, five tested positive cases,
three negative cases and a video walkthrough. Reviewer credentials belong in
the portal's private review fields.

The public listing connects to `https://mcp.parallelpreview.com/mcp` with OAuth.
The `extensions["com.openai"].auth` entry in `mcp.json` declares dynamic client
registration and the three endpoints from the server's OAuth discovery document.
Sign in to the dedicated App Review account by email before connecting the server.
Check the account name in the web app because OAuth can use an existing login.

A new package name or MCP origin requires a [new plugin submission](https://developers.openai.com/plugins/deploy/app-review#submitting-new-versions-for-review).
Use the new plugin's own verification token on its MCP hostname. Keep the previous
listing available during review and coordinate any migration of installations with OpenAI.
The server continues to serve installed clients at their approved endpoint, and
the feedback card remains readable at its approved resource URI
(`internal/mcp/feedback_card.go`). The packager checks that the manifest, MCP
server and skill dependency agree.

Use worldwide availability across the countries supported by the directory.
After approval, publish the approved package version. A built ZIP or a local
marketplace entry does not mean the plugin is publicly listed. See
[OpenAI's submission flow](https://developers.openai.com/plugins/deploy/submission)
for current portal requirements.

## Remote connection boundaries

- `sandbox_sync` and `sandbox_pull` require the separate local stdio adapter;
  the remote HTTP connection has no access to your computer's filesystem.
- Clone committed repository source into the box, or create a new project
  there. Export a patch or source archive with `sandbox_get` before stopping it.
  Editing a sandbox copy does not change your local checkout.
- Handovers and screen drafts show a feedback card in the conversation. When the
  person presses **Ask AI to fix**, the card posts a message into that
  conversation while it is open, or as soon as they return to it, and the AI
  reads the feedback and makes the next version.
- The skill respects the person's language during actual tasks; English is
  the default public documentation language, not a restriction on who can use
  the product.

## Validation

Validate both JSON files against their declared schemas, resolve all asset and
marketplace paths, validate skill frontmatter, and inspect the generated ZIP.
Verify OAuth discovery and confirm that unauthenticated MCP requests return
`401` with the discovery challenge. After authentication, verify `sandbox_list`
and complete an end-to-end task in ChatGPT before submission.

Official references: [Package format](https://developers.openai.com/plugins/build/plugins),
[Connect to ChatGPT](https://developers.openai.com/plugins/deploy/connect-chatgpt),
[Public review requirements](https://developers.openai.com/plugins/deploy/app-review).

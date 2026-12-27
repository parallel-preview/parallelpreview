# Releasing parallelpreview-mcp

`adapter/` in https://github.com/parallel-preview/parallelpreview is the only copy of the adapter. npm, the Claude Code
plugin marketplace, the Gemini CLI extension gallery, Glama and skills.sh all read this repository: there is no mirror.
The marketplace and gallery files they look for at the repository root (`.claude-plugin/`, `gemini-extension.json`,
`glama.json`, and `skills`, a link to `adapter/skills` that Gemini CLI reads) point into `adapter/`.

1. Bump `version` in `package.json`, refresh `tools.json` with `node catalogue.mjs` (the tool list and instructions the
   adapter gives before it is connected; it signs in with the adapter's saved sign-in, or `PARALLELSANDBOX_API_KEY`, of
   a test account) and commit it, then run `npm test` (all `*.test.mjs`). Before publishing a registered-session
   release, verify App submission after the first native turn exits, exact original-session continuation, the complete
   report read and the receipt for each supported provider. A skipped native test is not evidence of that route working.
   Run `npm pack --dry-run --json` and confirm all `bin` targets and their local imports are included. Do not publish,
   tag or push until these release checks pass.
   Keep the pinned versions in `.mcp.json`, `.claude-plugin/plugin.json` and `../gemini-extension.json` equal to
   `package.json` (`claude-channel.test.mjs` checks it) and run `claude plugin validate --strict .` at the repository
   root and in `adapter/`. The plugin and the Gemini extension
   start `npx -y parallelpreview-mcp@<version>`, so `main` moves to a release only once npm serves it (step 3).
2. Commit the release as `adapter: parallelpreview-mcp <version>`, tag it `adapter-v<version>` and push the tag alone.
   The tag starts `.github/workflows/adapter-publish.yml`, which runs the tests and publishes `adapter/` to npm from
   GitHub Actions with trusted publishing: npm's settings for the package name this repository and that workflow as its
   trusted publisher, so the run gets a short-lived OIDC credential and adds provenance, and no npm token is kept
   anywhere. Follow the run, and run it again on the tag if it failed:

```sh
git push origin refs/tags/adapter-v<version>
gh run watch --repo parallel-preview/parallelpreview
gh workflow run adapter-publish.yml --repo parallel-preview/parallelpreview --ref adapter-v<version>
```

The registry takes a couple of minutes to serve the new version, and `npm view` answers from the local cache, so it
can show the previous version long after a successful publish. Ask the registry itself instead:

```sh
curl -s https://registry.npmjs.org/parallelpreview-mcp | jq -r '."dist-tags".latest'
```

3. Once the raw npm registry (the `curl` above, not `npm view`) serves the version, push the release commit to `main`.
   The Gemini CLI gallery picks the release up by itself (the repository has the GitHub topic `gemini-cli-extension`
   and `gemini-extension.json` at its root); skills.sh lists `adapter/skills/parallelpreview/SKILL.md` once someone runs
   `npx skills add parallel-preview/parallelpreview`.
4. MCP Registry: bump `version` and `packages[0].version` in the registry's `server.json` (kept with the publisher's
   private key, outside this repository), then `mcp-publisher login http --domain parallelpreview.com --private-key …`
   and `mcp-publisher publish`. The server version and npm package version are independent. Check the publisher's
   actual supported commands; an unknown `validate` command is not successful validation. After publication, query the
   official Registry's latest-version endpoint and confirm both versions and the remote endpoint.

## SKILL.md

`skills/parallelpreview/` is the only copy of the agent guide: `SKILL.md` (how a piece of work goes, what the skill is
for) and `reference.md` (the box manual it points to). The npm package ships the folder, the ChatGPT and Codex plugin
(`chatgpt/`) copies it into its ZIP when it is packaged, and the website serves both files at
https://parallelpreview.com/skill/SKILL.md and https://parallelpreview.com/skill/reference.md from this repository (a
submodule of the website's repository). A change to them alone needs no npm release: commit it to `main` as
`SKILL.md: <what changed>` (no tag), then bump the website's submodule and deploy the website.

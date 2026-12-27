# server

The ParallelPreview server: boxes, reviews, feedback, designs, the MCP server, sign-in for MCP clients
(OAuth and API keys), the box URL proxy and environments.

| Package | What it does |
|---|---|
| `boxes` | Boxes, versions, reviews, feedback, designs, AI testers and the review twin's storage and HTTP API |
| `mcp` | The MCP server (`sandbox_*` tools) |
| `ai` | The one interface for calling a model, with Anthropic and OpenAI implementations |
| `placement` | Talks to box hosts through the hostd API |
| `edge` | Serves each box's URLs |
| `oauth`, `keys`, `oidc` | OAuth for MCP clients, API keys, OIDC tokens for boxes |
| `localauth` | Sign-in for a self-hosted server: the person whose computer runs it, with no sign-up |
| `envs`, `connector`, `tunnel` | Environments: reaching private networks from a box |
| `usage` | Measures box runtime, egress and storage |
| `db`, `migrations` | Postgres access and the schema |
| `leader`, `pool`, `ratelimit`, `lang`, `brand`, `jwtpeek` | Small shared pieces |

## Schema

`migrations/` is the core schema. `001_core.sql` is the baseline; add each change as the next numbered
file and never edit one that is pushed. `db.Migrate` applies them and records them in
`schema_migrations_core`. Another set (the hosted service keeps its billing tables in its own set) uses
`db.MigrateSet` with its own name and numbering.

## Optional services

`boxes.Deps` takes the hosted service's extras (credits, fixed egress IPs, short links, recording
frames, phones, member accounts). A self-hosted server leaves them nil and those features are off.

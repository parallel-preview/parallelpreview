# Public review evidence

The release is written in English for worldwide distribution. An empty
`publication.countries` list removes country restrictions. Distribution still
depends on the countries and accounts supported by OpenAI.

## Reproduce the review checks

Use a dedicated reviewer account with enough credits for one size-1 box. Keep
its API key in a private file outside this package; never commit it or put it
in the ZIP. The client reads that file and passes the authorization header to
curl through stdin, rather than a command-line argument.

```bash
python3 review/run_checks.py --key-file /absolute/private/reviewer-api-key.txt --keep-box
python3 review/record_walkthrough.py --key-file /absolute/private/reviewer-api-key.txt
```

The checks call the MCP URL in `mcp.json`, the server the plugin connects to
(`--endpoint` points them elsewhere), and follow the plugin's story:

1. **Build an app.** A sample to-do web app is built in its own environment;
   its page answers and its three tests pass.
2. **Hand over a version.** `sandbox_review` with `open: web`, the app's port
   and the path the person starts on puts the version in their row, with a
   link and `tellThePerson` to relay.
3. **Read the feedback.** A teammate opens that link without an account,
   circles the title on a screenshot and says to make it bigger. Resuming the
   review with its `reviewId` returns that report to the AI, and
   `sandbox_report` replays it with the circled image.
4. **Hand over the next version.** The AI makes the title bigger, checks the
   page and tests again and hands the next version over; the teammate's link
   now opens it.
5. **Show a screen draft first.** `sandbox_draft` draws a sign-up page for the
   person to circle, without a box; its link opens the draft in the app.

`run_checks.py` stops its box when it finishes; with `--keep-box` it leaves the
box for `record_walkthrough.py`, which records a headed browser on the box's
screen walking through the plugin's five positive test cases (the first
version, the screen draft, the circled note and the next version in use, the
teammate's review link, the wrap-up) and stops the box. The ignored `review/output/` directory holds private
transcripts, the circled screenshot, the recording and temporary access links;
it must not be published.

## Demo video

`demo_recording_url` in `plugin.json` is the recording `record_walkthrough.py`
makes: the five positive test cases against the MCP URL the plugin connects
to, with the reviewer account and sample data, labelled as direct MCP
validation. Record it after the release's MCP metadata is live and publish it
at that URL on the website.

## Tool effect rationale

The live endpoint must advertise the effects of every mode of a tool.

- Commands, reusable builds and browser JavaScript can overwrite data and
  contact arbitrary internet destinations: destructive and open-world.
- Stop removes sandbox files; process and device operations can terminate
  running work; local sync and pull can overwrite files. New review cards
  replace the old review and expose a review entry outside the chat.
- Version publication can replace a named version in the tenant's private
  registry. It is destructive and bounded to that tenant.
- Product feedback transmits a report to an external team. It is destructive
  and open-world, optional, and requires the person's authorization. It is
  never a prerequisite for stopping or handing over a box.
- URL screenshots can navigate to public websites. Service wiring can proxy
  an arbitrary external URL. Starting a sandbox can expose its service through
  a shareable preview URL. Review handoffs and status messages also reach
  people outside the chat. These are open-world operations. Wiring can replace
  a service route, so it is also marked destructive.
- Listing, reports, downloads, logs and version discovery are read-only
  operations confined to the connected account. Status can deliver pending
  human messages once, so it is not advertised as read-only.
- Screen handoff can involve the person signing in to an independently
  controlled service and is marked open-world. Named-secret injection changes
  bounded account state. Secret tools accept existing secret names, never
  literal credential values.

Official requirements: [Plugin submission](https://developers.openai.com/plugins/deploy/submission)
and [Remote MCP review](https://developers.openai.com/plugins/deploy/app-review).

# twin — the review twin and the AI testers

An AI that uses a version of your product the way a given person would, one screen at a time, and writes down
what that person would want changed. MIT licensed.

- **The review twin** is you: it learns how you review from what you said about the versions you were given (the review
  reports you sent, and what you typed to your coding agents about their work): how you go through a version, what you
  send back and how you want it changed, how you like things, when you pass. Every version your agent hands over, it
  goes through the way you do, then says what you would send back: first what differs from what you asked for, then what
  you always catch. Nothing to say means it passes. It learns with every report, looks at the pictures in it, and
  remembers the points of its own you threw out.
- **AI testers** are people made up from what the product is for, each with a different vision model.

Run it on any web address with your own key, nothing else:

```sh
ANTHROPIC_API_KEY=... parallelpreview twin https://your-app.example
```

## Packages

| Package | What it is |
|---|---|
| `twin` | The engine (`Engine.Run`), the twin's brief (`TwinPrompt`), learning the persona (`Read`, `Place`, `Profile`), AI testers (`People`, `TesterPrompt`, `Fresh`) |
| `twin/screen` | A tester's screen: its own headless Chromium, phone or desktop sized, one step at a time, every shot with the tappable things numbered. `Manager` keeps several by id |

The engine depends on two interfaces only:

- `ai.Client` (`server/ai`): one model call. Images are URLs or `data:` URLs.
- `twin.Screen`: open, do a step, close — the fields of `screen.OpenRequest`, `screen.Step` and `screen.Shot`. A
  `*screen.Manager` is one; inside a box, boxd serves the same thing at `POST /screens`, `POST /screens/{id}` and
  `DELETE /screens/{id}`, and a client of it maps HTTP 400 to `screen.ErrBadStep` and 502 to `screen.ErrBrowser`.

Where pictures go is a third, small one: `twin.Shots` (`DirShots` keeps them in a folder and gives the model data
URLs).

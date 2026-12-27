package mcp

import (
	"encoding/json"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// docker.go — the tools of a server whose boxes are containers on one machine's Docker (boxes.Deps.DockerArch): what
// such a box cannot do is not offered, and what works differently says so.

// hostedOnly are the tools that work only with the hosted service's machines and what stands around them: phones, a
// connector into the person's network, an image registry, a log service, the ParallelPreview team's inbox.
var hostedOnly = map[string]bool{
	"sandbox_device": true, "sandbox_environments": true, "sandbox_publish_version": true, "sandbox_versions": true, "sandbox_feedback": true,
	"logs_search": true, "logs_errors": true, "logs_tail": true,
}

// dockerParams are the parameters that read differently there; "" leaves the parameter out.
var dockerParams = map[string]map[string]string{
	"sandbox_start": {
		"environment": "", "restore": "", "egress": "", "egressId": "",
		"idleTimeoutMin":     "Minutes with no tool call before the box is stopped and deleted, /work with it. 0 or omitted: never; it is only paused when idle",
		"size":               "How much of this machine the box may use, in units of 2 CPUs and 4 GB of memory. Default 1, which fits web front ends with their production builds and most Node, Python and Go work; 0.5 is for one Chromium or a small script",
		"toolchains":         "java-17, java-21, android (to build; there is no emulator), dotnet, rust, flutter (web), esp32 (PlatformIO, compile only), python-3.12, python-3.13 (as python, python3 and pip; the system python3 is 3.11). Always on, no toolchain needed: Node, Go, Python 3.11, PHP, PowerShell, browsers, psql, redis-cli, mysql and ImageMagick",
		"waitForCapacitySec": "When this machine has no room for another box: keep waiting in this call up to this many seconds for one to stop, retrying every 15 seconds with progress, instead of failing at once. Capped by how long your client says it can wait in one call (25 seconds unless configured). No box exists until it starts",
	},
}

// dockerWords takes phones, archives and credits out of what the other tools say.
var dockerWords = strings.NewReplacer(
	" or a sandbox_device phone", "",
	" or a phone app on a device from sandbox_device", "",
	": without a phone attached, box becomes web", ": box becomes web",
	" Egress counts only what a box sends on connections it opens, not to private addresses or same-region S3: for a link, what this box sends", "",
	" stopsAt is when the idle rules archive the box unless something uses it before then; an archived box (status archived) keeps its disk until restorableUntil and any call restores it.",
	" stopsAt is when idleTimeoutMin deletes the box unless something uses it before then.",
	"free space, each /work directory, caches, /dev/shm and Docker", "free space, each /work directory, caches and /dev/shm",
	", stopsAt (when the idle rules archive it unless it is used before then) and restorableUntil (until when an archived box keeps its disk; any call on it restores it)",
	" and stopsAt (when idleTimeoutMin deletes it unless it is used before then)",
	"Live and archived boxes by default", "Live boxes by default",
	"a frozen or archived box", "a frozen box",
	" A running box uses credits until it is stopped.", "",
	" taken over, frozen or stopping) and archived ones", " taken over, frozen or stopping)",
)

const dockerStop = "Wrap up a piece of work that leaves nothing for the person to use, such as work checked by its tests alone (a version for them goes out with sandbox_review), by closing its environment. " +
	"The box is deleted with everything in it except its persistent folders. A review still waiting for the person is closed with it: this is also how a version waiting for them is cleared when they ask " +
	"(sandbox_waiting lists them), the same as Close on its card in their app, for boxes other conversations started too. Before deleting it checks /work and returns unsavedWork: what was not pushed to a git remote or kept in a persistent folder. " +
	"A box left running with neither a version handed over nor a stop shows in the person's app as \"AI stopped\" until someone decides what to do with it."

const dockerKeepWorkHint = " Only what you push to a git remote, bring back with sandbox_pull or keep in a persistent folder outlives this box (persist on sandbox_start, or POST /v1/boxes/{id}/persist/{name} attaches one to a running box): a stopped box is deleted."

// onDocker is the tool as such a server offers it; its Name is empty when it does not.
func onDocker(t mcp.Tool, arch string, p boxes.IdlePolicy) mcp.Tool {
	if hostedOnly[t.Name] {
		return mcp.Tool{}
	}
	switch t.Name {
	case "sandbox_start":
		t.Description = startWhatFor + "It is a box: a Linux container (" + arch + ") with Node, Go, Python, Chromium, psql, redis-cli, mysql and a virtual display. There is no Docker in it: run services as processes. " +
			startURLsAreYours + dockerIdleRules(p)
	case "sandbox_exec":
		t.Description = strings.Replace(t.Description, boxDockerFacts, " There is no Docker in the box.", 1)
	case "sandbox_stop":
		t.Description = dockerStop
	case "sandbox_review":
		t.Description = reviewDescriptionBody + " Unopened, the box is paused " + durationText(p.ReviewFreezeAfter) + " after the review or your last call, even with background commands or open pages; opening the review link or your next call wakes it; stopping the box closes the review."
	}
	t.Description = dockerWords.Replace(t.Description)
	t.RawInputSchema = json.RawMessage(dockerWords.Replace(string(t.RawInputSchema)))
	params := dockerParams[t.Name]
	if params == nil {
		return t
	}
	var schema map[string]any
	if err := json.Unmarshal(t.RawInputSchema, &schema); err != nil {
		return t
	}
	props, _ := schema["properties"].(map[string]any)
	if services, ok := props["services"].(map[string]any); ok { // running a published image needs Docker in the box
		if items, ok := services["items"].(map[string]any); ok {
			if of, ok := items["properties"].(map[string]any); ok {
				delete(of, "version")
				delete(of, "containerPort")
				delete(of, "env")
			}
		}
	}
	for name, description := range params {
		if description == "" {
			delete(props, name)
		} else if prop, ok := props[name].(map[string]any); ok {
			prop["description"] = description
		}
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return t
	}
	t.RawInputSchema = raw
	return t
}

// dockerIdleRules are the idle rules in sandbox_start's description there: a paused container keeps its memory, so an
// idle box costs nothing but that, and only idleTimeoutMin ever deletes one.
func dockerIdleRules(p boxes.IdlePolicy) string {
	return "An idle box is paused after " + durationText(p.FreezeAfter) + " without a call, with everything in it kept; the next call or page load wakes it. " +
		"Commands started with background: true (a dev server, a long build) keep it awake for up to " + durationText(p.BackgroundBusy) + " after your last call, and requests through the box's URLs for up to " + durationText(p.URLBusy) + ". " +
		"An unopened sandbox_review does not keep it awake; opening it wakes it. " +
		"When this machine has no room for another box it fails with \"no box capacity right now\" (HTTP 503 over REST); waitForCapacitySec waits for one to stop instead."
}

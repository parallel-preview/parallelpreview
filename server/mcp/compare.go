package mcp

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// compare.go — baseline: true on sandbox_exec: the same command runs once in your tree and once in the
// <dest>-baseline tree sent by sandbox_sync baseline, the failing tests on both sides are compared, and the
// result lists the ones that fail only in your version.
//
// Without this the agent would have to comm/diff two --- FAIL lists itself, first stripping timings like (0.00s)
// or the same test looks different. The comparison runs in the box (the full output never has to come back);
// only the sorted names are returned.

// compareScript runs in the box: it walks up from cwd to the directory that has a -baseline sibling, runs
// $PSBX_CMPCMD once on each side in turn (not concurrently: ports and databases would collide), extracts the
// failing test names, strips timings and numbering, and prints them in three groups. The most important parts
// (exit codes, counts, the tests failing only in yours) are printed last, since truncated output loses its start.
const compareScript = `set +e
W=${PSBX_WORK:-/work}
rel=${PSBX_CMPCWD#/work/}; rel=${rel#/}; rel=${rel%/}
d=$rel; rest=""
base=""
while [ -n "$d" ]; do
  if [ -d "$W/$d-baseline" ]; then base="$W/$d-baseline${rest:+/$rest}"; break; fi
  case "$d" in */*) rest="${d##*/}${rest:+/$rest}"; d="${d%/*}" ;; *) d="" ;; esac
done
if [ -z "$base" ]; then echo "PSBX_NOBASE"; exit 3; fi
if [ ! -d "$base" ]; then echo "PSBX_NOBASEDIR ${base#$W/}"; exit 3; fi
mkdir -p "$W/.sbx/logs"
L=$W/.sbx/logs/compare-$PSBX_CMPID
( cd "$W/$rel" && bash -c "$PSBX_CMPCMD" ) >"$L-mine.log" 2>&1; m=$?
( cd "$base" && bash -c "$PSBX_CMPCMD" ) >"$L-baseline.log" 2>&1; bl=$?
fails() {
  grep -a -E '^[[:space:]]*(--- FAIL: |FAIL[[:space:]]|not ok [0-9]+ |FAILED |ERROR |(✖|✕|×) )' "$1" |
    sed -E -e 's/^[[:space:]]+//' -e 's/[[:space:]]+$//' \
      -e 's/^--- FAIL: ([^ ]+).*/\1/' \
      -e 's/^FAIL[[:space:]]+([^[:space:]]+).*/FAIL \1/' \
      -e '/^not ok /{ s/^not ok [0-9]+ - //; s/ # .*$//; }' \
      -e 's/^(FAILED|ERROR) ([^ ]+).*/\1 \2/' \
      -e 's/^(✖|✕|×) //' -e 's/ \([0-9.]+ ?m?s\)$//' -e 's/ [0-9.]+ ?m?s$//' |
    cut -c1-200 | LC_ALL=C sort -u
}
fails "$L-mine.log" >"$L-mine.fail"
fails "$L-baseline.log" >"$L-baseline.fail"
LC_ALL=C comm -12 "$L-mine.fail" "$L-baseline.fail" | head -n 100 | sed 's/^/BOTH	/'
LC_ALL=C comm -13 "$L-mine.fail" "$L-baseline.fail" | head -n 100 | sed 's/^/FIXED	/'
LC_ALL=C comm -23 "$L-mine.fail" "$L-baseline.fail" | head -n 200 | sed 's/^/ONLY	/'
echo "PSBX_BASE ${base#$W/}"
echo "PSBX_COUNTS $(LC_ALL=C comm -23 "$L-mine.fail" "$L-baseline.fail" | wc -l) $(LC_ALL=C comm -12 "$L-mine.fail" "$L-baseline.fail" | wc -l) $(LC_ALL=C comm -13 "$L-mine.fail" "$L-baseline.fail" | wc -l)"
echo "PSBX_EXIT $m $bl"
`

type baselineRun struct {
	cmd, cwd, note, user, execID string
	timeoutSec                   int
	strict, background           bool
}

// compareResult is the parsed form of what the box prints back.
type compareResult struct {
	exitMine, exitBase       int
	onlyMine, both, fixed    []string
	nOnly, nBoth, nFixed     int
	baseDir                  string
	noBase, noBaseDir, found bool
}

// parseCompare reads compareScript's output. If the start was truncated the lists are shorter, but the counts
// and exit codes come last and are always present.
func parseCompare(stdout string) compareResult {
	var r compareResult
	for _, line := range strings.Split(stdout, "\n") {
		kind, rest, _ := strings.Cut(line, "\t")
		switch {
		case kind == "ONLY":
			r.onlyMine = append(r.onlyMine, rest)
		case kind == "BOTH":
			r.both = append(r.both, rest)
		case kind == "FIXED":
			r.fixed = append(r.fixed, rest)
		case line == "PSBX_NOBASE":
			r.noBase = true
		case strings.HasPrefix(line, "PSBX_NOBASEDIR "):
			r.noBaseDir, r.baseDir = true, strings.TrimPrefix(line, "PSBX_NOBASEDIR ")
		case strings.HasPrefix(line, "PSBX_BASE "):
			r.baseDir = strings.TrimPrefix(line, "PSBX_BASE ")
		case strings.HasPrefix(line, "PSBX_COUNTS "):
			f := strings.Fields(strings.TrimPrefix(line, "PSBX_COUNTS "))
			if len(f) == 3 {
				r.nOnly, _ = strconv.Atoi(f[0])
				r.nBoth, _ = strconv.Atoi(f[1])
				r.nFixed, _ = strconv.Atoi(f[2])
			}
		case strings.HasPrefix(line, "PSBX_EXIT "):
			f := strings.Fields(strings.TrimPrefix(line, "PSBX_EXIT "))
			if len(f) == 2 {
				r.exitMine, _ = strconv.Atoi(f[0])
				r.exitBase, _ = strconv.Atoi(f[1])
				r.found = true
			}
		}
	}
	return r
}

// oneLine folds the command into one line for the step's comment (a newline would turn the rest of the comment
// into a command to run).
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 150 {
		s = string(r[:150]) + "…"
	}
	return s
}

func (s *Server) execBaseline(ctx context.Context, b *boxes.Box, run baselineRun) (*mcp.CallToolResult, error) {
	if run.background {
		return mcp.NewToolResultError("baseline runs the command twice and compares the failures, so it waits for both: leave out background"), nil
	}
	cwd := strings.Trim(strings.TrimPrefix(strings.TrimSpace(run.cwd), "/work"), "/")
	if cwd == "" {
		return mcp.NewToolResultError("baseline needs cwd: the directory you synced with sandbox_sync baseline (or one inside it), so the same command can run in <dest>-baseline too"), nil
	}
	id := boxes.NewID()
	cmd := run.cmd
	if run.strict {
		cmd = "set -eo pipefail; " + cmd
	}
	// The step record shows which command is being compared (the line in the comment); the actual script and
	// command are passed through environment variables.
	req := boxes.ExecRequest{
		Cmd:  `eval "$PSBX_COMPARE"  # compare with baseline: ` + oneLine(run.cmd),
		Env:  map[string]string{"PSBX_COMPARE": compareScript, "PSBX_CMPCMD": cmd, "PSBX_CMPCWD": cwd, "PSBX_CMPID": id},
		Note: run.note, TimeoutSec: run.timeoutSec, User: run.user, ID: run.execID,
	}
	res, err := s.svc.Exec(ctx, b, req)
	if err != nil {
		return toolError(err), nil
	}
	r := parseCompare(res.Stdout)
	switch {
	case r.noBase:
		return mcp.NewToolResultError(fmt.Sprintf("no baseline next to %s: sync it first with sandbox_sync baseline (for example \"origin/main\"), which puts the earlier tree at <dest>-baseline, then run this again with cwd inside dest", cwd)), nil
	case r.noBaseDir:
		return mcp.NewToolResultError(fmt.Sprintf("%s does not exist in the baseline tree: the directory was added by your changes, so there is nothing to compare it with", r.baseDir)), nil
	case !r.found:
		out := execPayload(res)
		out["note"] = run.note
		out["error"] = "the comparison did not finish (timed out or was stopped); both outputs so far are in /work/.sbx/logs/compare-" + id + "-mine.log and -baseline.log"
		return s.withMessages(ctx, b, out), nil
	}
	logs := ".sbx/logs/compare-" + id
	out := map[string]any{
		"note": run.note, "exitCode": r.exitMine, "baselineExitCode": r.exitBase, "baselineCwd": r.baseDir,
		"onlyMine": nonNil(r.onlyMine), "alreadyFailing": nonNil(r.both), "fixedByMine": nonNil(r.fixed),
		"counts":  map[string]int{"onlyMine": r.nOnly, "alreadyFailing": r.nBoth, "fixedByMine": r.nFixed},
		"mineLog": logs + "-mine.log", "baselineLog": logs + "-baseline.log",
		"durationMs": res.DurationMs, "boxTime": res.At,
	}
	if res.ExecID != "" {
		out["execId"] = res.ExecID
	}
	summary := fmt.Sprintf("%d failing only with your changes, %d already failing before them, %d fixed by them.", r.nOnly, r.nBoth, r.nFixed)
	if r.nOnly+r.nBoth+r.nFixed == 0 && (r.exitMine != 0 || r.exitBase != 0) {
		summary += " No failing test names were recognized (go test, node --test, jest, vitest and pytest are), yet a run exited non-zero: read mineLog and baselineLog with sandbox_exec."
	}
	if len(r.onlyMine) < r.nOnly || len(r.both) < r.nBoth || len(r.fixed) < r.nFixed {
		summary += " The lists are cut; the complete ones are in " + logs + "-mine.fail and -baseline.fail."
	}
	out["summary"] = summary
	return s.withMessages(ctx, b, out), nil
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

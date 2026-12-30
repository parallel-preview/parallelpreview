package boxes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// persist.go — per-account persistent folders (sandbox_start { persist: ["<name>"] }).
//
// Each account can have named folders that are mounted at /persist/<name> when a box starts; the data survives the box
// stopping and is mounted again on the next start (e.g. Chrome's login data).
// The content is one tar.gz in the artifact bucket under tenants/<account>/persist/<name>/ (counts toward storage, deleted with
// the account); the box downloads and uploads it itself through URLs presigned by control (boxd exec runs
// persistRestoreScript and persistSaveScript), without going through control.
//
//   - Attach: restored at claim time (before the state turns ready); a folder is attached to one box at a time and can be
//     attached elsewhere only after that box ends. When boxd restarts and the box is claimed again, folders already attached to this box are not restored again (the copy in the box is newer).
//   - Save: on sandbox_stop and before freezing (if changed, programs holding files in the folder are first allowed to exit cleanly), and on POST /v1/boxes/{id}/persist/{name}/save (as is;
//     programs still writing files should be closed first). If no file name, size or modification time in the folder changed, nothing is uploaded and no program is stopped.
//     Someone needing the box while it is saved before an idle freeze calls the freeze off: the save stops where it is, the last saved copy stays the current one, and the background
//     commands and containers it had stopped are started again (resumeAfterSave).
//   - A frozen box reclaimed by the idle rule (it was saved before freezing), interrupted (machine lost), not answering when stopped or frozen, or not done within persistStopLimit on stop:
//     it cannot be saved; the last saved copy remains. Account deletion does not save: the folders are deleted with the account.
//
// Transfers go from the box to S3 in the same region: the host sends them by the normal route (boxes with a fixed egress
// bypass the gateway too), so they are not counted as egress traffic; storage is billed as artifact_storage.

const (
	persistRoot = "/persist"
	// maxPersistPerBox: the most folders one box can attach.
	maxPersistPerBox = 4
	// persistMaxBytes: the largest a saved copy (tar.gz) may be; larger content is not saved (the old copy is kept) and the user
	// is told to clean up.
	persistMaxBytes int64 = 4 << 30
	// persistTransferTimeout: the longest a folder restore or save may take (4 GiB takes a few minutes on a box's network).
	persistTransferTimeout = 30 * time.Minute
	// persistStopLimit: the longest saving persistent folders may take on stop. Whoever stops the box is waiting (the hosted cloud computer waits up to 4 minutes), and after saving boxd still
	// has to shut down and the VM be reclaimed; it is also shorter than the reaper's stopDeadline, so the two never reclaim the same box at once.
	persistStopLimit = 3*time.Minute + 30*time.Second
)

// persistResumeLimit: the longest resumeAfterSave may take: the longest wait persistSaveScript gives a program to end, and some seconds to start what it ended again. Within calledOffTTL.
const persistResumeLimit = 60 * time.Second

// persistAnswerTimeout: before saving folders on stop or freeze, how long to wait at most for the box to answer (canSavePersist; tests shorten it).
var persistAnswerTimeout = 10 * time.Second

var persistNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

// CleanPersist validates sandbox_start's persist: names are lowercase letters, digits, - and _ (at most 48 characters),
// duplicates are removed, at most maxPersistPerBox names.
func CleanPersist(names []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if !persistNameRe.MatchString(n) {
			return nil, fmt.Errorf("persist names are lowercase letters, digits, - and _ (at most 48, starting with a letter or digit): %q", n)
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	if len(out) > maxPersistPerBox {
		return nil, fmt.Errorf("a box can attach at most %d persistent folders", maxPersistPerBox)
	}
	return out, nil
}

// PersistKey is the artifact bucket key of a new copy (every save gets a new key; the old one is deleted only after the new
// one is recorded).
func PersistKey(tenantID, name string) string {
	return fmt.Sprintf("tenants/%s/persist/%s/%s-%s.tar.gz", tenantID, name, time.Now().UTC().Format("20060102T150405"), NewID())
}

// persistInUse turns a *PersistInUseError into a human-readable 409.
func persistInUse(e *PersistInUseError) error {
	if e.Stopping {
		return userErr(409, "persistent folder %q is attached to box %s, which is stopping; the folder is free once that box has stopped, usually within a few minutes: call this again then", e.Name, e.BoxID)
	}
	return userErr(409, "persistent folder %q is attached to box %s; a folder is attached to one box at a time: stop that box, or detach it there with DELETE /v1/boxes/%s/persist/%s", e.Name, e.BoxID, e.BoxID, e.Name)
}

// checkPersistFree is the pre-start check: none of these folders is attached to another box that has not ended.
func (s *Service) checkPersistFree(ctx context.Context, tenantID string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	inUse, err := s.store.PersistInUse(ctx, tenantID, names)
	if err != nil {
		return err
	}
	if inUse != nil {
		return persistInUse(inUse)
	}
	return nil
}

// boxResourceError: a resource the box needs (persistent folder, fixed egress) could not be attached at claim time. boxd has
// already received its config, so the box cannot go back to the warm pool; the start fails as a whole and the reason is
// returned to the caller as is, without retrying on another box (it would fail the same way). Exception: a fixed egress that
// cannot attach on that host (egressHostError) retries the start on another host.
type boxResourceError struct{ err error }

func (e *boxResourceError) Error() string { return e.err.Error() }
func (e *boxResourceError) Unwrap() error { return e.err }

// resourceUserErr is the error returned to the caller when a resource fails to attach at start: errors already meant for
// people (409 in use, 413 too large) are returned as is, anything else is a 502.
func resourceUserErr(e *boxResourceError) error {
	var ue *UserError
	if errors.As(e.err, &ue) {
		return ue
	}
	return userErr(502, "could not set up the box: %v", e.err)
}

// attachBoxResources attaches the box's fixed egress and persistent folders at claim time (after boxd accepts its config,
// before the state turns ready).
func (s *Service) attachBoxResources(ctx context.Context, b *Box) error {
	if err := s.connectEgress(ctx, b); err != nil {
		var ue *UserError
		if errors.As(err, &ue) {
			return &boxResourceError{fmt.Errorf("dedicated egress: %w", err)}
		}
		// Cannot attach on this host (no private IP could be assigned, or hostd does not see it on the interface): the start
		// retries on another host
		return &boxResourceError{&egressHostError{HostID: egressPlacement(b), Err: err}}
	}
	for _, name := range b.Persist {
		if _, err := s.attachPersist(ctx, b, name); err != nil {
			return &boxResourceError{err}
		}
	}
	return nil
}

// attachPersist attaches a folder to the box and restores its content; a folder already attached to this box is not
// restored again.
func (s *Service) attachPersist(ctx context.Context, b *Box, name string) (*PersistFolder, error) {
	f, already, err := s.store.AttachPersist(ctx, b.TenantID, name, b.ID)
	var inUse *PersistInUseError
	if errors.As(err, &inUse) {
		return nil, persistInUse(inUse)
	}
	if err != nil {
		return nil, err
	}
	if already {
		return f, nil
	}
	if err := s.restorePersist(ctx, b, f); err != nil {
		if derr := s.store.DetachPersist(context.WithoutCancel(ctx), b.TenantID, name, b.ID); derr != nil {
			log.Printf("[persist] detach %s from %s after a failed restore: %v", name, b.ID, derr)
		}
		return nil, fmt.Errorf("restore persistent folder %q into box %s: %w", name, b.ID, err)
	}
	log.Printf("[persist] box %s: attached %s (%d bytes saved)", b.ID, name, f.Bytes)
	return f, nil
}

// persistRestoreScript restores a folder inside the box: download, verify sha256, extract to staging, and swap in as
// /persist/<name> (anything already there is replaced entirely; the S3 copy is authoritative). A folder never saved becomes an
// empty folder. Staging lives under /persist so the swap is a rename within one file system.
const persistRestoreScript = `set -euo pipefail
dir="/persist/$PSBX_PERSIST_NAME"
mkdir -p /persist
chmod 0755 /persist
stage=$(mktemp -d "/persist/.restore-$PSBX_PERSIST_NAME.XXXXXX")
trap 'rm -rf "$stage"' EXIT
mkdir "$stage/new"
if [ -n "${PSBX_PERSIST_URL:-}" ]; then
  curl -fsS --retry 3 --retry-delay 2 --max-time 1800 -o "$stage/a.tgz" "$PSBX_PERSIST_URL"
  echo "$PSBX_PERSIST_SHA256  $stage/a.tgz" | sha256sum -c --quiet -
  tar -xzf "$stage/a.tgz" -C "$stage/new"
  rm -f "$stage/a.tgz"
fi
if [ -e "$dir" ] || [ -L "$dir" ]; then mv "$dir" "$stage/old"; fi
mv "$stage/new" "$dir"
printf '{"bytes":%s}\n' "$(du -sb "$dir" | cut -f1)"
`

// persistSaveScript saves a folder inside the box: compute the manifest (if unchanged, upload nothing and stop no program); if changed and quiesce is requested, first make
// programs holding files inside exit and recompute the manifest; pack as tar.gz, upload to the presigned URL, and print sha256, size and manifest.
// Chromium browsers are asked to close first, and the rest only after they are gone (SIGTERM, 20 seconds), then SIGKILL if still there. A browser gets SIGINT, sent to its main process only:
// on Linux it takes SIGTERM as a logout and leaves without writing the last 30 seconds of cookies, so a sign-in just made is lost; the same happens when its children, or an xvfb-run or
// timeout wrapped around it, get SIGTERM first. One that cannot close because it is asking the person something (leave during a download?) is given 35 seconds: cookies are written every 30 seconds,
// so after one write they are in. The main process is found by walking up from the network process holding a Cookies file and from the zygote (there from the start): the first one whose command line has no --type=,
// and only if it is the same executable (an app embedding Chromium is started by another program and gets SIGTERM like any program); with --single-process the main process holds Cookies itself,
// and its command line must have Chromium's flags, otherwise it is another program reading that file. A browser whose profile is elsewhere and only works in this folder or keeps its cache here
// is closed as a browser too. After the browsers are gone a wrapping script may start one again: look again before asking the rest, and a new one gets SIGINT as well;
// with SIGTERM it sometimes takes the full 20 seconds to leave.
// While a program is creating and deleting files, find returns 1 when an entry vanishes midway; those are gone anyway and do not count as a failure. A find without -printf also returns 1
// with an empty list, which would then count as unchanged every time, so it is tried once at the start and fails the save if unsupported.
// One save per folder at a time, a later one waits for the earlier: the packing tar holds the files open too, and a later save would take it for a program to stop.
// A save cut off midway (timeout, called off, the control stopping it gone) is killed as a whole process group, the trap does not run, and the half-packed file stays on the box's disk:
// persistResumeScript clears it when the box goes on running, otherwise the next save does.
// With PSBX_PERSIST_ROUND (a freeze, which may not go through), each program asked to end is written to /persist/.ended-<round> as pid:deadline:container:job:name, for persistResumeScript;
// job is the sandbox_exec command it belongs to (PSBX_JOB_ID, which boxd gives every command and its children inherit).
const persistSaveScript = `set -euo pipefail
dir="/persist/$PSBX_PERSIST_NAME"
if [ ! -d "$dir" ]; then echo '{"missing":true}'; exit 0; fi
exec 9>"/persist/.save-$PSBX_PERSIST_NAME.lock"
flock 9
rm -rf "/persist/.save-$PSBX_PERSIST_NAME".??????
round="${PSBX_PERSIST_ROUND:-}"
if [ -n "$round" ]; then find /persist -maxdepth 1 -name '.ended-*' ! -name ".ended-$round" -delete; fi
find "$dir" -maxdepth 0 -printf ''
manifest() { (cd "$dir" && { find . -printf '%P\t%y\t%s\t%T@\t%m\n' || true; } | LC_ALL=C sort | sha256sum | cut -d' ' -f1); }
# processes holding (or working in) files that match these conditions
holders() {
  { find /proc/[0-9]*/cwd /proc/[0-9]*/fd -maxdepth 1 -type l ! -path "/proc/$$/*" \( "$@" \) -printf '%h\n' 2>/dev/null || true; } |
    cut -d/ -f3 | sort -u
}
# a process's state (st) and parent (up), empty once it is gone; whether its command line has this argument
look() { local s; s=$(cat "/proc/$1/stat" 2>/dev/null) || true; s=${s##*) }; st=${s%% *}; s=${s#* }; up=${s%% *}; }
has() { grep -qaF -- "$2" "/proc/$1/cmdline" 2>/dev/null; }
# whether process $1 or one of its ancestors is in list $2 (spaces before, after and between), kept in p; empty when none is
within() {
  p=$1
  while [ "${p:-0}" -gt 1 ]; do
    case "$2" in *" $p "*) return 0 ;; esac
    look "$p"; p=$up
  done
  p=""
}
# programs with something in this folder: browsers are browser main processes (the value is the signal to send; each one only once, as a second SIGINT makes it leave without writing),
# others are the rest. Main processes are found by walking up from anything holding a Cookies file and from zygotes; other programs read Cookies files too, so one holding it itself
# counts only with browser flags
declare -A browsers=()
others=()
look_around() {
  local pid here mains=" "
  here=$(holders -lname "$dir" -o -lname "$dir/*")
  for pid in $(holders -lname '*/Cookies') $(grep -lasF -- --type=zygote /proc/[0-9]*/cmdline | cut -d/ -f3); do
    p=$pid
    while has "$p" --type=; do look "$p"; p=${up:-0}; done
    [ "$p" != "$pid" ] || has "$p" --user-data-dir || has "$p" --single-process || continue
    if [ "/proc/$p/exe" -ef "/proc/$pid/exe" ]; then mains="$mains$p "; fi
  done
  browsers=() others=()
  for pid in $here; do
    within "$pid" "$mains"
    if [ -n "$p" ]; then browsers[$p]=INT; else others+=("$pid"); fi
  done
}
# the container a process runs in, the job it belongs to, and its name
container_of() { { grep -oE '[0-9a-f]{64}' "/proc/$1/cgroup" | tail -n 1; } 2>/dev/null || true; }
job_of() { { tr '\0' '\n' <"/proc/$1/environ" | sed -n 's/^PSBX_JOB_ID=//p' | tail -n 1 | tr -cd 'a-z0-9'; } 2>/dev/null || true; }
name_of() { { tr -cd 'A-Za-z0-9._-' <"/proc/$1/comm"; } 2>/dev/null || true; }
# ask these processes to end: SIGINT for browsers, SIGTERM for the rest; wait at most $1 seconds, then SIGKILL
ask() {
  local halves=$(($1 * 2)) limit=$((EPOCHSECONDS + $1)) left pid i p asked; shift
  for pid; do
    if [ -n "$round" ]; then
      asked="$pid:$limit:$(container_of "$pid"):$(job_of "$pid"):$(name_of "$pid")"
      # one that left by itself before it was asked is not on the list
      if [ -e "/proc/$pid" ]; then printf '%s\n' "$asked" >>"/persist/.ended-$round"; fi
    fi
    kill -"${browsers[$pid]:-TERM}" "$pid" 2>/dev/null || true
  done
  for ((i = 0; i < halves; i++)); do
    left=" "
    # processes that exited but were not reaped yet (zombies) count as gone
    for pid; do look "$pid"; [ -n "$st" ] && [ "$st" != Z ] && left="$left$pid "; done
    [ "$left" != " " ] || return 0
    # when a page asks whether to leave (unsent text), the browser waits for an answer forever: ending its tab lets it go on closing
    if [ "$i" = 10 ]; then
      # shellcheck disable=SC2013
      for pid in $(grep -lasF -- --type=renderer /proc/[0-9]*/cmdline | cut -d/ -f3); do
        within "$pid" " ${!browsers[*]} "
        [ -z "$p" ] || kill -TERM "$pid" 2>/dev/null || true
      done
    fi
    sleep 0.5
  done
  # shellcheck disable=SC2086
  kill -KILL $left 2>/dev/null || true
}
m=$(manifest)
if [ "${PSBX_PERSIST_IF_CHANGED:-}" = 1 ] && [ "$m" = "${PSBX_PERSIST_MANIFEST:-}" ]; then
  printf '{"unchanged":true,"manifest":"%s"}\n' "$m"
  exit 0
fi
if [ "${PSBX_PERSIST_QUIESCE:-}" = 1 ]; then
  look_around; ask 35 "${!browsers[@]}"
  # a wrapping script may have started the browser again, so look again before asking the other programs
  look_around; ask 20 "${others[@]}" "${!browsers[@]}"
  m=$(manifest)
fi
stage=$(mktemp -d "/persist/.save-$PSBX_PERSIST_NAME.XXXXXX")
trap 'rm -rf "$stage"' EXIT
set +e
# Chromium's SingletonLock/SingletonCookie/SingletonSocket point at the box that wrote them (hostname-pid, a socket in /tmp)
# and remain even after a clean exit; if saved, Chromium in the next box treats the profile as in use by another computer
# and refuses to open it: exclude them
tar -C "$dir" -I 'gzip -1' -cf "$stage/a.tgz" --warning=no-file-changed --warning=no-file-removed \
  --exclude=SingletonLock --exclude=SingletonCookie --exclude=SingletonSocket .
rc=$?
set -e
# 1 means files changed while packing (a program is still open): the archive is still usable
[ "$rc" -le 1 ] || exit "$rc"
bytes=$(stat -c %s "$stage/a.tgz")
if [ "$bytes" -gt "$PSBX_PERSIST_MAX" ]; then printf '{"tooLarge":true,"bytes":%s}\n' "$bytes"; exit 0; fi
sha=$(sha256sum "$stage/a.tgz" | cut -d' ' -f1)
curl -fsS --retry 3 --retry-delay 2 --max-time 1800 -X PUT -T "$stage/a.tgz" "$PSBX_PERSIST_URL" >/dev/null
printf '{"sha256":"%s","bytes":%s,"manifest":"%s"}\n' "$sha" "$bytes" "$m"
`

// persistResumeScript lets a box go on after a freeze that did not go through. It ends what is left of that round's save (everything it runs has PSBX_PERSIST_ROUND in its environment;
// this script has the round under another name), clears half-packed files, except of a folder another save holds, waits for the programs that were asked to end
// (SIGKILL after the time persistSaveScript gave them), and starts the containers that ended with them again. It prints them all: {"ended":[{"job","name"}, {"container","started"}]}.
const persistResumeScript = `set -uo pipefail
round="$PSBX_PERSIST_RESUME"
for ((i = 0; i < 30; i++)); do
  left=$(grep -lasF -- "PSBX_PERSIST_ROUND=$round" /proc/[0-9]*/environ | cut -d/ -f3)
  [ -n "$left" ] || break
  # shellcheck disable=SC2086
  kill -KILL $left 2>/dev/null
  sleep 0.1
done
for lock in /persist/.save-*.lock; do
  [ -e "$lock" ] || continue
  name=${lock#/persist/.save-}; name=${name%.lock}
  (flock -n 9 || exit 0; rm -rf "/persist/.save-$name".??????) 9>"$lock"
done
alive() { local s; s=$(cat "/proc/$1/stat" 2>/dev/null); s=${s##*) }; s=${s%% *}; [ -n "$s" ] && [ "$s" != Z ]; }
ended=""
declare -A containers=()
if [ -f "/persist/.ended-$round" ]; then
  while IFS=: read -r pid limit container job name; do
    while alive "$pid"; do
      if [ "$EPOCHSECONDS" -ge "$limit" ]; then kill -KILL "$pid" 2>/dev/null; fi
      sleep 0.1
    done
    if [ -n "$container" ]; then containers[$container]=$name; else ended="$ended,{\"job\":\"$job\",\"name\":\"$name\"}"; fi
  done <"/persist/.ended-$round"
  rm -f "/persist/.ended-$round"
fi
# a container goes on running when its main program was not among those stopped, or Docker has started it again
up() { [ "$(docker inspect -f '{{.State.Running}}' "$1" 2>/dev/null)" = true ]; }
for c in "${!containers[@]}"; do
  for ((i = 0; i < 15; i++)); do up "$c" || break; sleep 0.2; done
  if up "$c"; then continue; fi
  label=$(docker inspect -f '{{.Name}}' "$c" 2>/dev/null | tr -cd 'A-Za-z0-9._-')
  if timeout 20 docker start "$c" >/dev/null 2>&1; then started=true; else started=false; fi
  ended="$ended,{\"container\":\"${label:-${containers[$c]}}\",\"started\":$started}"
done
printf '{"ended":[%s]}\n' "${ended#,}"
`

// persistExec runs control's own command inside the box (not an agent step, not recorded, runs even while a person has taken
// over) and decodes the JSON on the last output line.
func (s *Service) persistExec(ctx context.Context, b *Box, script, note string, env map[string]string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, persistTransferTimeout+time.Minute)
	defer cancel()
	req := ExecRequest{Cmd: script, Env: env, TimeoutSec: int(persistTransferTimeout.Seconds()), Note: note, ReadOnly: true}
	if !slices.Contains(b.BoxdFeatures, FeatureExecReadOnly) {
		req.ReadOnly = false
	}
	res, err := s.boxd.Exec(ctx, b, b.BoxToken, req)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if res.ExitCode != 0 || res.TimedOut {
		tail := strings.TrimSpace(res.Stderr)
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		return fmt.Errorf("exit %d (timed out %v): %s", res.ExitCode, res.TimedOut, tail)
	}
	if err := json.Unmarshal([]byte(last), out); err != nil {
		return fmt.Errorf("unexpected output %q: %w", last, err)
	}
	return nil
}

func (s *Service) restorePersist(ctx context.Context, b *Box, f *PersistFolder) error {
	env := map[string]string{"PSBX_PERSIST_NAME": f.Name}
	if f.ObjectKey != "" {
		url, err := s.boxFiles.PresignGet(ctx, f.ObjectKey, persistTransferTimeout)
		if err != nil {
			return err
		}
		env["PSBX_PERSIST_URL"], env["PSBX_PERSIST_SHA256"] = url, f.SHA256
	}
	var out struct {
		Bytes int64 `json:"bytes"`
	}
	return s.persistExec(ctx, b, persistRestoreScript, "Restore persistent folder "+f.Name, env, &out)
}

// persistSaveMode is how to save: quiesce first makes programs holding files in the folder exit (stopping the box);
// ifChanged uploads nothing if unchanged. round names the freeze it is for, which may not go through: resumeAfterSave with the same round then lets the box go on.
type persistSaveMode struct {
	quiesce   bool
	ifChanged bool
	round     string
}

// savePersist saves one folder in the box as a new copy and returns the saved folder (the existing one if unchanged).
func (s *Service) savePersist(ctx context.Context, b *Box, name string, mode persistSaveMode) (*PersistFolder, error) {
	f, err := s.store.GetPersist(ctx, b.TenantID, name)
	if err != nil {
		return nil, err
	}
	if f.BoxID != b.ID {
		return nil, ErrPersistNotAttached
	}
	key := PersistKey(b.TenantID, name)
	url, err := s.boxFiles.PresignPut(ctx, key, persistTransferTimeout)
	if err != nil {
		return nil, err
	}
	env := map[string]string{"PSBX_PERSIST_NAME": name, "PSBX_PERSIST_URL": url, "PSBX_PERSIST_MAX": strconv.FormatInt(persistMaxBytes, 10), "PSBX_PERSIST_MANIFEST": f.Manifest}
	if mode.quiesce {
		env["PSBX_PERSIST_QUIESCE"] = "1"
	}
	if mode.ifChanged && f.ObjectKey != "" {
		env["PSBX_PERSIST_IF_CHANGED"] = "1"
	}
	if mode.round != "" {
		env["PSBX_PERSIST_ROUND"] = mode.round
	}
	var out struct {
		SHA256    string `json:"sha256"`
		Bytes     int64  `json:"bytes"`
		Manifest  string `json:"manifest"`
		Unchanged bool   `json:"unchanged"`
		Missing   bool   `json:"missing"`
		TooLarge  bool   `json:"tooLarge"`
	}
	if err := s.persistExec(ctx, b, persistSaveScript, "Save persistent folder "+name, env, &out); err != nil {
		// Cut off after the upload, the new copy is on S3 with nothing pointing at it
		_ = s.artifacts.Delete(context.WithoutCancel(ctx), key)
		return nil, fmt.Errorf("save persistent folder %q of box %s: %w", name, b.ID, err)
	}
	// Uploaded: record it even if the freeze it was for is called off right now
	ctx = context.WithoutCancel(ctx)
	switch {
	case out.Unchanged:
		return f, nil
	case out.Missing:
		// The folder was deleted: treat it as empty, so the next attach gets an empty folder (the S3 copy stays until the next
		// save replaces it)
		return nil, userErr(409, "/persist/%s no longer exists in box %s, so nothing was saved; the last saved copy is kept", name, b.ID)
	case out.TooLarge:
		return nil, userErr(413, "/persist/%s in box %s is %d bytes packed, over the %d byte limit; nothing was saved and the last saved copy is kept", name, b.ID, out.Bytes, persistMaxBytes)
	}
	old, err := s.store.CommitPersistSave(ctx, b.TenantID, name, b.ID, key, out.SHA256, out.Manifest, out.Bytes)
	if err != nil {
		_ = s.artifacts.Delete(context.WithoutCancel(ctx), key)
		return nil, err
	}
	if old != "" && old != key {
		if err := s.artifacts.Delete(context.WithoutCancel(ctx), old); err != nil {
			log.Printf("[persist] delete the previous copy %s: %v", old, err)
		}
	}
	log.Printf("[persist] box %s: saved %s (%d bytes)", b.ID, name, out.Bytes)
	return s.store.GetPersist(ctx, b.TenantID, name)
}

// canSavePersist: before stopping or freezing, ask whether the box can save its folders now; a box with no folders attached needs no save. Someone is waiting, so a box that does not answer
// is not waited on: at most persistAnswerTimeout, after which the folders keep their last saved copies.
// A refused connection or an unknown box token is asked again every second: usually boxd just restarted, is back in two seconds, and its heartbeat after checking in has control claim it again.
// A stopping box is no longer claimed, so this must be asked before turning stopping.
// A box already shutting down cannot save: usually it is being stopped a second time (boxd reports when it shuts down and control reclaims it again), and the first stop saved;
// one that hit idleTimeoutMin and that boxd shut down itself was saved by nobody, and the copy saved before its last freeze remains.
func (s *Service) canSavePersist(ctx context.Context, b *Box) bool {
	list, err := s.store.PersistOfBox(ctx, b.ID)
	if err != nil {
		log.Printf("[persist] folders of %s: %v", b.ID, err)
		return false
	}
	if len(list) == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, persistAnswerTimeout)
	defer cancel()
	for {
		h, err := s.boxd.Health(ctx, b, b.BoxToken)
		switch {
		case err != nil:
		case h.State == "terminated" || h.State == "stopping":
			log.Printf("[persist] box %s is already %s, its folders keep their last saved copies", b.ID, h.State)
			return false
		default:
			return true
		}
		select {
		case <-ctx.Done():
			if !errors.Is(ctx.Err(), context.Canceled) {
				log.Printf("[persist] box %s does not answer, its folders keep their last saved copies: %v", b.ID, err)
			}
			return false
		case <-time.After(time.Second):
		}
	}
}

// savePersistBeforeStop saves every folder attached to the box on stop: programs holding files inside are first made to exit, at most persistStopLimit. Call it only after canSavePersist.
func (s *Service) savePersistBeforeStop(ctx context.Context, b *Box) {
	ctx, cancel := context.WithTimeout(ctx, persistStopLimit)
	defer cancel()
	s.savePersistAll(ctx, b, persistSaveMode{quiesce: true, ifChanged: true})
}

// savePersistAll saves every folder attached to the box (on stop, before freezing); failures are only logged and do not block stopping or freezing.
func (s *Service) savePersistAll(ctx context.Context, b *Box, mode persistSaveMode) {
	list, err := s.store.PersistOfBox(ctx, b.ID)
	if err != nil {
		log.Printf("[persist] folders of %s: %v", b.ID, err)
		return
	}
	for _, f := range list {
		if _, err := s.savePersist(ctx, b, f.Name, mode); err != nil {
			log.Printf("[persist] box %s: %v", b.ID, err)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return // the freeze it was for was called off
		}
	}
}

// resumeAfterSave lets a box go on running after a freeze that did not go through (called off, or the host could not freeze it) had begun to save its folders: it ends what is left of the save,
// and starts again the containers and background commands the save had stopped, as they were started. What it does not start again (a program of a foreground command, or started by the person
// on the screen, or one of several programs of a command that goes on) is named on the box's timeline. Call it while the box is still held (before EndFreeze): whoever is waiting then finds its servers running, and no call starts one twice.
func (s *Service) resumeAfterSave(ctx context.Context, b *Box, round string) {
	ctx, cancel := context.WithTimeout(ctx, persistResumeLimit)
	defer cancel()
	if cur, err := s.store.Get(ctx, b.ID); err != nil || cur.Status != StatusReady {
		return // being stopped: whoever stops it saves the folders again
	}
	var out struct {
		Ended []struct {
			Job       string `json:"job"`
			Name      string `json:"name"`
			Container string `json:"container"`
			Started   bool   `json:"started"`
		} `json:"ended"`
	}
	if err := s.persistExec(ctx, b, persistResumeScript, "Go on after saving persistent folders", map[string]string{"PSBX_PERSIST_RESUME": round}, &out); err != nil {
		log.Printf("[persist] box %s goes on running, but what saving its folders stopped is unknown: %v", b.ID, err)
		return
	}
	if len(out.Ended) == 0 {
		return
	}
	jobs := map[string]ProcStatus{}
	for deadline := time.Now().Add(jobEndWait); ; {
		procs, _, err := s.boxd.Procs(ctx, b, b.BoxToken, -1)
		if err != nil {
			log.Printf("[persist] box %s: list its background commands: %v", b.ID, err)
			return
		}
		running := false
		for _, p := range procs {
			jobs[p.BgID] = p
		}
		for _, e := range out.Ended {
			running = running || jobs[e.Job].Running
		}
		// A command goes on running when only some of its programs were stopped, such as a script that starts its server again by itself: it is left to do so
		if !running || !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(jobEndPoll):
		}
	}
	var ended []ProcStatus
	var restarted, not, left []string
	seen := map[string]bool{}
	for _, e := range out.Ended {
		if e.Container != "" {
			if e.Started {
				restarted = append(restarted, "container "+e.Container)
			} else {
				not = append(not, "container "+e.Container)
			}
			continue
		}
		p, ok := jobs[e.Job]
		key := e.Job
		if !ok || p.Running {
			key += ":" + e.Name
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		switch {
		case !ok:
			not = append(not, e.Name)
		case p.Running:
			left = append(left, fmt.Sprintf("%s of %q", e.Name, jobLabel(p)))
		default:
			ended = append(ended, p)
		}
	}
	again, failed := s.rerun(ctx, b, ended, "restart after its files were being saved")
	restarted, not = append(restarted, again...), append(not, failed...)
	var did []string // what is still missing first: a long line is cut at its end
	if len(not) > 0 {
		did = append(did, "stopped to save its folders and not restarted: "+strings.Join(not, ", "))
	}
	if len(left) > 0 {
		did = append(did, "left to its command: "+strings.Join(left, ", "))
	}
	if len(restarted) > 0 {
		did = append(did, "restarted: "+strings.Join(restarted, ", "))
	}
	summary := "went on instead of freezing; " + strings.Join(did, "; ")
	s.recordNow(ctx, b, eventFields{Kind: EventStart, Summary: summary})
	log.Printf("[persist] box %s %s", b.ID, summary)
}

// jobEndWait: how long a command is given to end after the programs it ran were stopped, looked at every jobEndPoll.
const (
	jobEndWait = 3 * time.Second
	jobEndPoll = 200 * time.Millisecond
)

// detachPersistAll is cleanup when a box ends: detaches all its folders (saving already happened on stop).
func (s *Service) detachPersistAll(ctx context.Context, b *Box) {
	if err := s.store.DetachAllPersist(ctx, b.ID); err != nil {
		log.Printf("[persist] detach the folders of %s: %v", b.ID, err)
	}
}

// PersistView is one folder in GET /v1/persist and sandbox_status.
type PersistView struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Bytes   int64  `json:"bytes"`
	SavedAt string `json:"savedAt,omitempty"`
	BoxID   string `json:"boxId,omitempty"`
}

func (s *Service) persistView(ctx context.Context, f *PersistFolder) PersistView {
	v := PersistView{Name: f.Name, Path: persistRoot + "/" + f.Name, Bytes: f.Bytes}
	if f.SavedAt != nil {
		v.SavedAt = f.SavedAt.UTC().Format(time.RFC3339)
	}
	if held, err := persistHeldBy(ctx, s.store.db, f); err == nil && held != nil {
		v.BoxID = held.BoxID
	}
	return v
}

// ListPersistFolders serves GET /v1/persist.
func (s *Service) ListPersistFolders(ctx context.Context, tenantID string) ([]PersistView, error) {
	list, err := s.store.ListPersist(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := []PersistView{}
	for _, f := range list {
		out = append(out, s.persistView(ctx, f))
	}
	return out, nil
}

// BoxPersist returns the folders attached to the box (for sandbox_status).
func (s *Service) BoxPersist(ctx context.Context, b *Box) []PersistView {
	if len(b.Persist) == 0 {
		return nil
	}
	out := []PersistView{}
	for _, name := range b.Persist {
		f, err := s.store.GetPersist(ctx, b.TenantID, name)
		if err != nil {
			continue
		}
		out = append(out, s.persistView(ctx, f))
	}
	return out
}

// DeletePersistFolder serves DELETE /v1/persist/{name}: deletes the folder together with its saved content.
func (s *Service) DeletePersistFolder(ctx context.Context, tenantID, name string) error {
	if !persistNameRe.MatchString(name) {
		return ErrNotFound
	}
	key, err := s.store.DeletePersist(ctx, tenantID, name)
	var inUse *PersistInUseError
	if errors.As(err, &inUse) {
		return persistInUse(inUse)
	}
	if err != nil {
		return err
	}
	if key != "" {
		if err := s.artifacts.Delete(ctx, key); err != nil {
			log.Printf("[persist] delete %s: %v", key, err)
		}
	}
	return nil
}

// AttachPersistToBox serves POST /v1/boxes/{id}/persist/{name}: attaches a folder to a running box (restored to
// /persist/<name>).
func (s *Service) AttachPersistToBox(ctx context.Context, b *Box, name string) (PersistView, error) {
	names, err := CleanPersist([]string{name})
	if err != nil {
		return PersistView{}, userErr(400, "%v", err)
	}
	name = names[0]
	if err := s.ready(ctx, b); err != nil {
		return PersistView{}, err
	}
	if !slices.Contains(b.Persist, name) && len(b.Persist) >= maxPersistPerBox {
		return PersistView{}, userErr(400, "a box can attach at most %d persistent folders", maxPersistPerBox)
	}
	f, err := s.attachPersist(ctx, b, name)
	if err != nil {
		return PersistView{}, err
	}
	if err := s.store.AddBoxPersist(ctx, b.ID, name); err != nil {
		return PersistView{}, err
	}
	return s.persistView(ctx, f), nil
}

// SavePersistOfBox serves POST /v1/boxes/{id}/persist/{name}/save: saves now (programs using the folder should be closed
// first so the saved copy is complete).
func (s *Service) SavePersistOfBox(ctx context.Context, b *Box, name string) (PersistView, error) {
	if err := s.ready(ctx, b); err != nil {
		return PersistView{}, err
	}
	f, err := s.savePersist(ctx, b, name, persistSaveMode{ifChanged: true})
	if errors.Is(err, ErrPersistNotAttached) || errors.Is(err, ErrNotFound) {
		return PersistView{}, userErr(404, "persistent folder %q is not attached to box %s", name, b.ID)
	}
	if err != nil {
		return PersistView{}, err
	}
	return s.persistView(ctx, f), nil
}

// DetachPersistFromBox serves DELETE /v1/boxes/{id}/persist/{name}: saves, detaches, and deletes the copy in the box (it can
// then be attached to another box).
func (s *Service) DetachPersistFromBox(ctx context.Context, b *Box, name string) (PersistView, error) {
	if err := s.ready(ctx, b); err != nil {
		return PersistView{}, err
	}
	f, err := s.savePersist(ctx, b, name, persistSaveMode{quiesce: true, ifChanged: true})
	if errors.Is(err, ErrPersistNotAttached) || errors.Is(err, ErrNotFound) {
		return PersistView{}, userErr(404, "persistent folder %q is not attached to box %s", name, b.ID)
	}
	if err != nil {
		return PersistView{}, err
	}
	if err := s.store.DetachPersist(ctx, b.TenantID, name, b.ID); err != nil {
		return PersistView{}, err
	}
	if err := s.store.RemoveBoxPersist(ctx, b.ID, name); err != nil {
		return PersistView{}, err
	}
	var out struct{}
	if err := s.persistExec(ctx, b, `rm -rf "/persist/$PSBX_PERSIST_NAME"; echo '{}'`, "Detach persistent folder "+name, map[string]string{"PSBX_PERSIST_NAME": name}, &out); err != nil {
		log.Printf("[persist] remove /persist/%s from %s: %v", name, b.ID, err)
	}
	f.BoxID = ""
	return s.persistView(ctx, f), nil
}

// PutPersistContent serves PUT /v1/persist/{name}/content: replaces the folder's content directly, without a box (tar.gz whose
// top level is the folder's contents), for migrating existing data. Rejected while the folder is attached to a box that has
// not ended. The body is first written to a temp file (to compute sha256 and size), then uploaded to S3.
func (s *Service) PutPersistContent(ctx context.Context, tenantID, name string, body io.Reader) (PersistView, error) {
	names, err := CleanPersist([]string{name})
	if err != nil {
		return PersistView{}, userErr(400, "%v", err)
	}
	name = names[0]
	if inUse, err := s.store.PersistInUse(ctx, tenantID, names); err != nil {
		return PersistView{}, err
	} else if inUse != nil {
		return PersistView{}, persistInUse(inUse)
	}
	tmp, err := os.CreateTemp("", "persist-*.tar.gz")
	if err != nil {
		return PersistView{}, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(body, persistMaxBytes+1))
	if err != nil {
		return PersistView{}, err
	}
	if n > persistMaxBytes {
		return PersistView{}, userErr(413, "content is over the %d byte limit", persistMaxBytes)
	}
	if n < 2 {
		return PersistView{}, userErr(400, "content must be a gzip-compressed tar archive")
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return PersistView{}, err
	}
	magic := make([]byte, 2)
	if _, err := io.ReadFull(tmp, magic); err != nil || magic[0] != 0x1f || magic[1] != 0x8b {
		return PersistView{}, userErr(400, "content must be a gzip-compressed tar archive")
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return PersistView{}, err
	}
	key := PersistKey(tenantID, name)
	if err := s.putPersistObject(ctx, key, tmp, n); err != nil {
		return PersistView{}, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	old, err := s.store.ImportPersist(ctx, tenantID, name, key, sum, n)
	var inUse *PersistInUseError
	if errors.As(err, &inUse) {
		_ = s.artifacts.Delete(context.WithoutCancel(ctx), key)
		return PersistView{}, persistInUse(inUse)
	}
	if err != nil {
		_ = s.artifacts.Delete(context.WithoutCancel(ctx), key)
		return PersistView{}, err
	}
	if old != "" {
		if err := s.artifacts.Delete(context.WithoutCancel(ctx), old); err != nil {
			log.Printf("[persist] delete the previous copy %s: %v", old, err)
		}
	}
	log.Printf("[persist] tenant %s: imported %s (%d bytes)", tenantID, name, n)
	f, err := s.store.GetPersist(ctx, tenantID, name)
	if err != nil {
		return PersistView{}, err
	}
	return s.persistView(ctx, f), nil
}

// PersistContentURL serves GET /v1/persist/{name}/content: a download URL (valid one hour) for the folder's current copy.
func (s *Service) PersistContentURL(ctx context.Context, tenantID, name string) (string, time.Time, error) {
	f, err := s.store.GetPersist(ctx, tenantID, name)
	if err != nil {
		return "", time.Time{}, err
	}
	if f.ObjectKey == "" {
		return "", time.Time{}, userErr(404, "persistent folder %q has not been saved yet", name)
	}
	return s.presignGetUntil(ctx, f.ObjectKey, time.Hour)
}

// persistObjectPutter is artifact storage that can stream an upload from a file (S3Artifacts); test fakes without it read the
// whole file and Put it.
type persistObjectPutter interface {
	PutStream(ctx context.Context, key, contentType string, body io.ReadSeeker, size int64) error
}

func (s *Service) putPersistObject(ctx context.Context, key string, f *os.File, size int64) error {
	if p, ok := s.artifacts.(persistObjectPutter); ok {
		return p.PutStream(ctx, key, "application/gzip", f, size)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	return s.artifacts.Put(ctx, key, "application/gzip", raw)
}

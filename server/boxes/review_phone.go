package boxes

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// review_phone.go — when a review's phone is gone, opening the review restores it by itself without waiting for the AI.
//
// Phones normally freeze and wake with their box (device_service.go), but a phone can disappear entirely: the device host
// restarted, the frozen snapshot is gone, or bringing it back failed and it was reclaimed. Without this the person could
// only wait for the AI to reattach a device and hand over again. So:
//  1. When a review is handed over (sandbox_review open: box) with phones attached, each phone's installed apps are saved
//     in the box afterward (reviewPhoneDir): Android pulls APKs with adb pull, iPhone pulls the simulator's .app with
//     psbx-ios pull; it also records which review this is and each phone's platform, model, version and the app open at handover.
//  2. When the person opens the review in the app (WakeForPerson: box page, review link, use, watch) and the waiting review
//     needs the screen but the box has no phone, and the saved copy belongs to this review: lease a phone of the same
//     platform, reinstall those apps and open the one that was open at handover. Meanwhile the app reports "phone coming
//     back" from WakeProgress. Copies saved for another review are not used (a later desktop-app review gets no phone).
// App data on the phone (sign-in state, current page) cannot be recovered: the restored apps are freshly installed and launched.

const (
	// reviewPhoneDir is where phone apps are saved at handover: recipe.tsv lists each phone and its apps; <index>/ holds the APKs or .app.
	reviewPhoneDir = "/work/.sbx/review-phone"
	// reviewPhoneRestoreMax caps one phone restore: a stopped device host must boot and a new iPhone needs a simulator built (up to 6 minutes each), plus installing apps.
	reviewPhoneRestoreMax = 15 * time.Minute
	// reviewPhoneRetryAfter is the wait before retrying a failed restore: while the person keeps the review open the app checks in every minute and triggers it again, or the person can press retry.
	reviewPhoneRetryAfter = 20 * time.Second
	// reviewPhoneNoStashWait: when the box has no apps saved at handover (older reviews, or the save failed), don't look in the box again for this long.
	reviewPhoneNoStashWait = 10 * time.Minute
)

// reviewPhone is one phone recorded at handover: platform, model, version and the apps saved from it.
type reviewPhone struct {
	Index     int
	Platform  string
	Model     string
	OSVersion string
	Apps      []reviewPhoneApp
	// Launch is the app open at handover (Android package name, iPhone bundle id), opened after restoring.
	Launch string
}

// reviewPhoneApp is one app saved from a phone. Android APKs are under <dir>/<index>/<ID>/;
// iPhone apps are <dir>/<index>/<Bundle> (the .app folder).
type reviewPhoneApp struct {
	ID     string
	Bundle string
}

var (
	reviewPhoneAppID  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	reviewPhoneBundle = regexp.MustCompile(`^[A-Za-z0-9._ -]+\.app$`)
)

// reviewPhoneStashFuncs are the two shell functions that save apps. Each phone writes to $new/<index>.part first; if saving
// fails the whole phone is dropped (it will not be restored).
// Variables are shared with the outer script (sh has no local), so root, new, ok and n must not be used.
//
// Android: the top app at handover (dumpsys resumed activity) is the one to open; if it is not user-installed (home screen),
// open the most recently installed or updated one. All user-installed apps (pm list packages -3) are saved, since the reviewed
// app may need another app to test with. Split APKs are pulled together and reinstalled with install-multiple.
// iPhone: every ApplicationType = User app on the simulator is saved (listapps); the running one (launchctl UIKitApplication) is the one to open.
const reviewPhoneStashFuncs = `ok='^[A-Za-z0-9._-]+$'
stash_android() {
  i=$1; s=$2; d="$new/$i"; out="$new/$i.part"
  mkdir -p "$d" || return 1
  adb -s "$s" get-state >/dev/null 2>&1 || return 1
  top=$(adb -s "$s" shell dumpsys activity activities 2>/dev/null | tr -d '\r' | grep -m1 -E 'topResumedActivity|mResumedActivity' | sed -n 's#.* u[0-9][0-9]* \([A-Za-z0-9._]*\)/.*#\1#p')
  pkgs=$(adb -s "$s" shell pm list packages -3 2>/dev/null | tr -d '\r' | sed -n 's/^package://p' | grep -E "$ok")
  [ -n "$pkgs" ] || return 1
  launch=
  for p in $pkgs; do
    mkdir -p "$d/$p" || return 1
    for f in $(adb -s "$s" shell pm path "$p" 2>/dev/null | tr -d '\r' | sed -n 's/^package://p'); do
      adb -s "$s" pull "$f" "$d/$p/" >/dev/null 2>&1 || return 1
    done
    ls "$d/$p"/*.apk >/dev/null 2>&1 || return 1
    printf 'app\t%s\t%s\n' "$i" "$p" >> "$out"
    [ "$p" = "$top" ] && launch=$p
  done
  if [ -z "$launch" ]; then
    launch=$(for p in $pkgs; do
      t=$(adb -s "$s" shell dumpsys package "$p" 2>/dev/null | tr -d '\r' | sed -n 's/^ *lastUpdateTime=//p' | head -n 1)
      printf '%s\t%s\n' "$t" "$p"
    done | sort -r | head -n 1 | cut -f2)
  fi
  printf 'launch\t%s\t%s\n' "$i" "$launch" >> "$out"
}
stash_ios() {
  i=$1; d="$new/$i"; out="$new/$i.part"
  mkdir -p "$d" || return 1
  command -v psbx-ios >/dev/null 2>&1 || return 1
  running=$(psbx-ios simctl spawn '{udid}' launchctl list 2>/dev/null | tr -d '\r' | sed -n 's/.*UIKitApplication:\([A-Za-z0-9._-]*\)\[.*/\1/p' | grep -v '^com\.apple\.' | sort -u)
  apps=$(psbx-ios simctl listapps '{udid}' 2>/dev/null | tr -d '\r' | awk '/^    "?[A-Za-z0-9._-]+"? = +\{/ { id = $1; gsub(/"/, "", id) } /ApplicationType = User;/ { print id }' | sort -u)
  [ -n "$apps" ] || apps=$running
  [ -n "$apps" ] || return 1
  launch=
  for a in $apps; do
    printf '%s' "$a" | grep -qE "$ok" || continue
    p=$(psbx-ios simctl get_app_container '{udid}' "$a" app 2>/dev/null | tr -d '\r' | tail -n 1)
    case "$p" in /*.app) ;; *) continue ;; esac
    bn=$(basename "$p")
    printf '%s' "$bn" | grep -qE '^[A-Za-z0-9._ -]+\.app$' || continue
    psbx-ios pull "$p" "$d/" >/dev/null 2>&1 || return 1
    [ -d "$d/$bn" ] || return 1
    printf 'app\t%s\t%s\t%s\n' "$i" "$a" "$bn" >> "$out"
    if [ -z "$launch" ] && printf '%s\n' "$running" | grep -qx "$a"; then launch=$a; fi
  done
  grep -q '^app' "$out" 2>/dev/null || return 1
  [ -n "$launch" ] || launch=$(sed -n '1s/^app\t[0-9]*\t\([^\t]*\).*/\1/p' "$out")
  printf 'launch\t%s\t%s\n' "$i" "$launch" >> "$out"
}
`

// reviewPhoneStashScript runs in the box after handover: saves each ready phone, and only replaces the previous review's copy once all are done.
// The first line of recipe.tsv records the review; restoring only accepts the waiting one. The last output line is {"phones":N}.
func reviewPhoneStashScript(reviewID string, devs []*Device) string {
	var sb strings.Builder
	sb.WriteString("root=" + reviewPhoneDir + "\nnew=\"$root.new\"\nrm -rf \"$new\" && mkdir -p \"$new\" || exit 1\n")
	sb.WriteString(reviewPhoneStashFuncs)
	sb.WriteString("n=0\n")
	for i, d := range devs {
		idx := strconv.Itoa(i)
		fmt.Fprintf(&sb, "printf 'phone\\t%%s\\t%%s\\t%%s\\t%%s\\n' %s %s %s %s > \"$new/%s.part\"\n", idx, shq(d.Platform), shq(d.Model), shq(d.OSVersion), idx)
		call := "stash_ios " + idx
		if d.Platform == PlatformAndroid {
			call = "stash_android " + idx + " " + shq(d.Serial)
		}
		fmt.Fprintf(&sb, "if %s; then n=$((n + 1)); else rm -rf \"$new/%s\" \"$new/%s.part\"; fi\n", call, idx, idx)
	}
	fmt.Fprintf(&sb, "{ printf 'review\\t%%s\\n' %s; cat \"$new\"/*.part 2>/dev/null; } > \"$new/recipe.tsv\"\n", shq(reviewID))
	sb.WriteString(`rm -f "$new"/*.part
rm -rf "$root" && mv "$new" "$root" || exit 1
printf '{"phones":%s}\n' "$n"
`)
	return sb.String()
}

// parseReviewPhones reads recipe.tsv: the review line says which review saved it, a phone line starts a phone, and app and
// launch lines attach to the same index. Unknown lines and malformed values are skipped; phones with no apps are dropped (nothing to open).
func parseReviewPhones(tsv string) (reviewID string, phones []reviewPhone) {
	var out []reviewPhone
	byIndex := map[int]int{}
	for _, line := range strings.Split(tsv, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) == 2 && f[0] == "review" && reviewPhoneAppID.MatchString(f[1]) {
			reviewID = f[1]
			continue
		}
		if len(f) < 3 {
			continue
		}
		idx, err := strconv.Atoi(f[1])
		if err != nil || idx < 0 || idx >= maxDevicesPerBox {
			continue
		}
		if f[0] == "phone" {
			if len(f) < 5 || !ValidPlatform(f[2]) {
				continue
			}
			byIndex[idx] = len(out)
			out = append(out, reviewPhone{Index: idx, Platform: f[2], Model: f[3], OSVersion: f[4]})
			continue
		}
		at, ok := byIndex[idx]
		if !ok || !reviewPhoneAppID.MatchString(f[2]) {
			continue
		}
		p := &out[at]
		switch f[0] {
		case "app":
			app := reviewPhoneApp{ID: f[2]}
			if p.Platform == PlatformIOS {
				if len(f) < 4 || !reviewPhoneBundle.MatchString(f[3]) {
					continue
				}
				app.Bundle = f[3]
			}
			p.Apps = append(p.Apps, app)
		case "launch":
			p.Launch = f[2]
		}
	}
	for _, p := range out {
		if len(p.Apps) > 0 {
			phones = append(phones, p)
		}
	}
	return reviewID, phones
}

// reviewPhoneInstallScript reinstalls the saved apps on the replacement phone and opens the one open at handover. The last output line is {"ok":true}.
// Android first waits for boot to finish (a new emulator needs over ten seconds after adb sees it); iPhone first syncs the .app to this lease's Mac work/ and then installs.
func reviewPhoneInstallScript(p reviewPhone, d *Device) string {
	dir := reviewPhoneDir + "/" + strconv.Itoa(p.Index)
	var sb strings.Builder
	if p.Platform == PlatformAndroid {
		fmt.Fprintf(&sb, "s=%s; d=%s\n", shq(d.Serial), shq(dir))
		sb.WriteString(`for _ in $(seq 1 90); do [ "$(adb -s "$s" shell getprop sys.boot_completed 2>/dev/null | tr -d '\r')" = 1 ] && break; sleep 2; done
put() { set -- "$d/$1"/*.apk; [ -e "$1" ] || return 1; if [ $# -gt 1 ]; then adb -s "$s" install-multiple -r -t -g "$@"; else adb -s "$s" install -r -t -g "$1"; fi; }
`)
		for _, a := range p.Apps {
			fmt.Fprintf(&sb, "put %s >&2 || exit 1\n", shq(a.ID))
		}
		if p.Launch != "" {
			fmt.Fprintf(&sb, "adb -s \"$s\" shell monkey -p %s -c android.intent.category.LAUNCHER 1 >/dev/null 2>&1 || exit 1\n", shq(p.Launch))
		}
	} else {
		rel := strings.TrimPrefix(dir, "/work/")
		fmt.Fprintf(&sb, "psbx-ios sync %s >&2 || exit 1\n", shq(dir))
		for _, a := range p.Apps {
			fmt.Fprintf(&sb, "psbx-ios install %s >&2 || exit 1\n", shq(rel+"/"+a.Bundle))
		}
		if p.Launch != "" {
			fmt.Fprintf(&sb, "psbx-ios launch %s >&2 || exit 1\n", shq(p.Launch))
		}
	}
	sb.WriteString("echo '{\"ok\":true}'\n")
	return sb.String()
}

// stashReviewPhones saves (in the background, after handover) the apps on the box's phones, so a phone that is gone when the
// person opens the review can be restored from it. Failure is only logged: the review proceeds, it just cannot be restored.
func (s *Service) stashReviewPhones(ctx context.Context, b *Box, reviewID string) {
	devs, err := s.store.ListDevicesForBox(ctx, b.ID)
	if err != nil {
		log.Printf("[review-phone] box %s list phones: %v", b.ID, err)
		return
	}
	var ready []*Device
	for _, d := range devs {
		if d.Status == DeviceReady && len(ready) < maxDevicesPerBox {
			ready = append(ready, d)
		}
	}
	var out struct {
		Phones int `json:"phones"`
	}
	if len(ready) == 0 {
		return
	}
	if err := s.persistExec(ctx, b, reviewPhoneStashScript(reviewID, ready), "交件：把手機上的 App 存一份，手機不見時照它補回來", nil, &out); err != nil {
		log.Printf("[review-phone] box %s save phone apps at handover: %v", b.ID, err)
		return
	}
	log.Printf("[review-phone] box %s review %s: of %d phone(s), saved apps for %d", b.ID, reviewID, len(ready), out.Phones)
}

// readReviewPhones reads the list saved at handover and which review saved it; returns empty if the box has none (older reviews).
func (s *Service) readReviewPhones(ctx context.Context, b *Box) (string, []reviewPhone, error) {
	var out struct {
		Recipe string `json:"recipe"`
	}
	script := "f=" + reviewPhoneDir + "/recipe.tsv\n" +
		`[ -f "$f" ] || { echo '{"recipe":""}'; exit 0; }` + "\n" +
		`printf '{"recipe":"%s"}\n' "$(base64 -w 0 < "$f")"` + "\n"
	if err := s.persistExec(ctx, b, script, "看交件時存下的手機 App", nil, &out); err != nil {
		return "", nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(out.Recipe)
	if err != nil {
		return "", nil, fmt.Errorf("recipe: %w", err)
	}
	reviewID, phones := parseReviewPhones(string(raw))
	return reviewID, phones, nil
}

// maybeRestoreReviewPhone: when a person opens the box (WakeForPerson) and the waiting review needs the screen but the box has
// no phone (neither open nor frozen), restore from the copy saved at handover (in the background; progress via WakeProgress).
// Only one restore per box at a time: boxes.phone_restore_until is the claim, across control tasks.
// Returns immediately if the review is not a phone review, the phone is still there (frozen ones wake with the box), a restore is running, or one just failed.
func (s *Service) maybeRestoreReviewPhone(ctx context.Context, b *Box) {
	if b.Status != StatusReady && b.Status != StatusTakeover {
		return
	}
	r, err := s.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil || !r.Screen {
		return
	}
	open, err := s.store.ListOpenDevicesForBox(ctx, b.ID)
	if err != nil || len(open) > 0 {
		return
	}
	claimed, err := s.store.ClaimPhoneRestore(ctx, b.ID, reviewPhoneRestoreMax)
	if err != nil || !claimed {
		if err != nil {
			log.Printf("[review-phone] box %s claim phone restore: %v", b.ID, err)
		}
		return
	}
	stashedFor, phones, err := s.readReviewPhones(ctx, b)
	if err != nil || len(phones) == 0 || stashedFor != r.ID {
		reason := "no phone apps were saved in the box when this review was handed over"
		if err != nil {
			reason = "read the saved phone apps: " + err.Error()
		}
		s.finishPhoneRestore(ctx, b.ID, reason, reviewPhoneNoStashWait)
		return
	}
	if err := s.store.SetPhoneRestorePlatform(ctx, b.ID, phones[0].Platform); err != nil {
		log.Printf("[review-phone] box %s record restoring platform: %v", b.ID, err)
	}
	log.Printf("[review-phone] box %s review phone is gone and the person opened the review: restoring %d phone(s) from the saved apps", b.ID, len(phones))
	go func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewPhoneRestoreMax)
		defer cancel()
		if err := s.restoreReviewPhones(rctx, b, phones); err != nil {
			log.Printf("[review-phone] box %s phone restore failed (retried when the person opens it again after %s): %v", b.ID, reviewPhoneRetryAfter, err)
			s.finishPhoneRestore(rctx, b.ID, err.Error(), reviewPhoneRetryAfter)
			return
		}
		s.finishPhoneRestore(rctx, b.ID, "", 0)
	}()
}

func (s *Service) finishPhoneRestore(ctx context.Context, boxID, reason string, wait time.Duration) {
	if err := s.store.FinishPhoneRestore(context.WithoutCancel(ctx), boxID, reason, wait); err != nil {
		log.Printf("[review-phone] box %s release phone restore claim: %v", boxID, err)
	}
}

// restoreReviewPhones leases phones, reinstalls the apps and opens them. If the handover's version or model can no longer be
// leased (400), the platform default is used. If the apps fail to install, the new phone is released: an empty phone left
// behind would look like the phone is still there next time and block another restore.
func (s *Service) restoreReviewPhones(ctx context.Context, b *Box, phones []reviewPhone) error {
	for _, p := range phones {
		d, err := s.AttachDevice(ctx, b, p.Platform, p.OSVersion, p.Model)
		var ue *UserError
		if err != nil && errors.As(err, &ue) && ue.Status == 400 && (p.OSVersion != "" || p.Model != "") {
			d, err = s.AttachDevice(ctx, b, p.Platform, "", "")
		}
		if err != nil {
			return fmt.Errorf("lease a %s phone: %w", p.Platform, err)
		}
		var out struct {
			OK bool `json:"ok"`
		}
		if err := s.persistExec(ctx, b, reviewPhoneInstallScript(p, d), "交件的手機不見了：在補上的手機裝回交件時的 App", nil, &out); err != nil {
			if rerr := s.ReleaseDeviceFor(context.WithoutCancel(ctx), b, d.ID); rerr != nil && !errors.Is(rerr, ErrNotFound) {
				log.Printf("[review-phone] box %s release %s after failed app reinstall: %v", b.ID, d.ID, rerr)
			}
			return fmt.Errorf("reinstall the review's apps on the new %s phone: %w", p.Platform, err)
		}
		log.Printf("[review-phone] box %s restored %s phone %s, reinstalled %d app(s), opened %s", b.ID, p.Platform, d.ID, len(p.Apps), p.Launch)
	}
	// The screen shows a phone again: record it now instead of waiting for the next heartbeat, so the app does not treat it as having no screen
	if err := s.store.SetScreenInUse(ctx, b.ID, true); err != nil {
		log.Printf("[review-phone] box %s mark screen in use after restore: %v", b.ID, err)
	}
	return nil
}

// ClaimPhoneRestore claims the box's phone restore slot (released by itself after ttl): only succeeds when no restore is running and no post-failure wait is pending.
func (s *Store) ClaimPhoneRestore(ctx context.Context, boxID string, ttl time.Duration) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE boxes SET phone_restore = '', phone_restore_error = '',
		phone_restore_until = now() + $2::interval
		WHERE id = $1 AND (phone_restore_until IS NULL OR phone_restore_until <= now())`, boxID, fmt.Sprintf("%d seconds", int(ttl.Seconds())))
	if err := oneRow(res, err); err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// SetPhoneRestorePlatform records which platform's phone is being restored (WakeState reports it as phone).
func (s *Store) SetPhoneRestorePlatform(ctx context.Context, boxID, platform string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET phone_restore = $2 WHERE id = $1`, boxID, platform)
	return err
}

// FinishPhoneRestore releases the restore claim: on success (empty reason, wait 0) it just releases; on failure it records the reason and blocks retries for wait.
func (s *Store) FinishPhoneRestore(ctx context.Context, boxID, reason string, wait time.Duration) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET phone_restore = '', phone_restore_error = $2,
		phone_restore_until = CASE WHEN $3::int > 0 THEN now() + $3::int * interval '1 second' END
		WHERE id = $1`, boxID, reason, int(wait.Seconds()))
	return err
}

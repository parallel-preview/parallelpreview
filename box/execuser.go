package box

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// execuser.go — sandbox_exec's user: commands run as root by default, and user: "tester" uses a non-root user instead.
// Programs that switch uid (setpriv, one uid per member for isolation) break their tests when run as root: the child switches to another uid and
// cannot enter the 0700 temp directories root created (t.TempDir), and the whole suite reports a pile of false failures; run as non-root, the program never switches uid and the normal path is what gets tested.
// The user is created on first use: uid 1000 if free (the image often already has admin there, in which case the next free one), with its own HOME,
// and added to the docker group if there is one (testcontainers and the like need docker).

// ExecUserTester is the only non-root user sandbox_exec's user parameter accepts.
const ExecUserTester = "tester"

// ValidExecUser: empty and root mean root, tester is the non-root user, anything else is refused.
func ValidExecUser(name string) bool {
	return name == "" || name == "root" || name == ExecUserTester
}

type execUser struct {
	name   string
	uid    uint32
	gid    uint32
	groups []uint32
	home   string
}

// execUsers remembers users already looked up (or created); ensure can be swapped so tests do not need a real useradd.
type execUsers struct {
	mu     sync.Mutex
	known  map[string]*execUser
	ensure func(name string) (*execUser, error)
}

func (u *execUsers) get(name string) (*execUser, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if eu, ok := u.known[name]; ok {
		return eu, nil
	}
	ensure := u.ensure
	if ensure == nil {
		ensure = ensureSystemUser
	}
	eu, err := ensure(name)
	if err != nil {
		return nil, err
	}
	if u.known == nil {
		u.known = map[string]*execUser{}
	}
	u.known[name] = eu
	return eu, nil
}

// ensureSystemUser looks up the user name and creates it with useradd if missing.
func ensureSystemUser(name string) (*execUser, error) {
	if _, err := user.Lookup(name); err != nil {
		args := []string{"--create-home", "--shell", "/bin/bash", "--user-group"}
		if _, err := user.LookupId("1000"); err != nil {
			args = append(args, "--uid", "1000")
		}
		if _, err := user.LookupGroup("docker"); err == nil {
			args = append(args, "--groups", "docker")
		}
		if out, err := exec.Command("useradd", append(args, name)...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("create user %s: %v: %s", name, err, strings.TrimSpace(string(out)))
		}
	}
	return lookupExecUser(name)
}

func lookupExecUser(name string) (*execUser, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return nil, err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, err
	}
	eu := &execUser{name: name, uid: uint32(uid), gid: uint32(gid), home: u.HomeDir}
	if ids, err := u.GroupIds(); err == nil {
		for _, id := range ids {
			if g, err := strconv.ParseUint(id, 10, 32); err == nil {
				eu.groups = append(eu.groups, uint32(g))
			}
		}
	}
	if eu.home == "" {
		eu.home = "/home/" + name
	}
	if err := os.MkdirAll(eu.home, 0o755); err != nil {
		return nil, err
	}
	_ = os.Chown(eu.home, int(eu.uid), int(eu.gid))
	return eu, nil
}

// credential is what exec.Cmd needs to run as this user.
func (eu *execUser) credential() *syscall.Credential {
	return &syscall.Credential{Uid: eu.uid, Gid: eu.gid, Groups: eu.groups}
}

// env overrides root's HOME and the like (for duplicate names in exec.Cmd's Env the last one wins).
func (eu *execUser) env() []string {
	return []string{"HOME=" + eu.home, "USER=" + eu.name, "LOGNAME=" + eu.name, "TMPDIR=" + eu.tmpDir()}
}

// tmpDir is this user's own temp directory (/tmp/u<uid>). /tmp is shared by every uid: a test run as root that switches to another uid
// creates a uid-named directory like /tmp/claude-<uid> for it, owned by someone else, and a CLI later run as that uid refuses it
// (Temp directory /tmp/claude-1001 is owned by uid 97884). A TMPDIR per user avoids the collision.
func (eu *execUser) tmpDir() string {
	return "/tmp/u" + strconv.FormatUint(uint64(eu.uid), 10)
}

// ensureTmpDir makes sure before each command that tmpDir exists, belongs to the user and only the user can enter it: /tmp may have been cleaned, or someone else may have created it first.
func (eu *execUser) ensureTmpDir() error {
	dir := eu.tmpDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Lchown(dir, int(eu.uid), int(eu.gid)); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// scriptPrelude runs after the login shell has read /etc/profile.d, which sets GOPATH to /root/go, unreadable and unwritable for non-root.
func (eu *execUser) scriptPrelude() string {
	return `export GOPATH="$HOME/go" PATH="$HOME/go/bin:$PATH"; `
}

// handOver lets this user write to dir: root-owned files and directories under dir are given to the user (/work/.sbx is left alone).
// Only root's files change: changing the owner of a data directory mounted into a container (Postgres is uid 999) would stop the container from starting.
// It runs every time: files root later creates with sync or commands are taken over the next time this user runs.
func (eu *execUser) handOver(dir, workDir string) error {
	rel, err := filepath.Rel(workDir, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil // directories outside /work are left alone
	}
	sbx := filepath.Join(workDir, ".sbx")
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				return nil
			}
			return err
		}
		if p == sbx {
			return filepath.SkipDir
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid == 0 {
			_ = os.Lchown(p, int(eu.uid), int(eu.gid))
		}
		return nil
	})
}

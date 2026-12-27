package box

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// iosmaster_test.go — several psbx-ios connecting to the Mac for the first time at once: only one SSH master connection is opened, and none may print
// "ControlSocket ... already exists, disabling multiplexing".
// Needs a real sshd: runs only with PSBX_SSHD_TEST=1 and sshd, ssh-keygen and flock available (it starts a temporary sshd on 127.0.0.1).
func TestIOSShimOpensOneSSHMasterUnderConcurrency(t *testing.T) {
	if os.Getenv("PSBX_SSHD_TEST") != "1" {
		t.Skip("runs only with PSBX_SSHD_TEST=1 (starts a real sshd)")
	}
	for _, b := range []string{"/usr/sbin/sshd", "ssh-keygen", "flock", "ssh"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skip("no " + b)
		}
	}
	root := t.TempDir()
	run := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v %s", name, args, err, out)
		}
	}
	hostKey, clientKey := filepath.Join(root, "host"), filepath.Join(root, "client")
	run("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", hostKey)
	run("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", clientKey)
	pub, _ := os.ReadFile(clientKey + ".pub")
	ak := filepath.Join(root, "authorized_keys")
	// a forced command, as on the Mac: whatever is sent runs only this one.
	if err := os.WriteFile(ak, []byte(`restrict,command="echo ran" `+strings.TrimSpace(string(pub))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cfg := filepath.Join(root, "sshd_config")
	me := "root"
	if u := os.Getenv("USER"); u != "" {
		me = u
	}
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("Port %d\nListenAddress 127.0.0.1\nHostKey %s\nAuthorizedKeysFile %s\nPermitRootLogin prohibit-password\nStrictModes no\nUsePAM no\nPidFile %s/sshd.pid\nMaxStartups 50\nAllowUsers %s\n",
		port, hostKey, ak, root, me)), 0o600); err != nil {
		t.Fatal(err)
	}
	// sshd needs its privilege separation directory; the box has no sshd service installed, so the empty directory is missing.
	if _, err := os.Stat("/run/sshd"); err != nil {
		if os.Geteuid() != 0 {
			t.Skip("no /run/sshd, and not root so it cannot be created")
		}
		if err := os.MkdirAll("/run/sshd", 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(root, "sshd.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	sshd := exec.Command("/usr/sbin/sshd", "-D", "-e", "-f", cfg)
	sshd.Stdout, sshd.Stderr = logFile, logFile
	sshd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sshd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		// each connection's sshd child process must be ended too.
		_ = syscall.Kill(-sshd.Process.Pid, syscall.SIGKILL)
		_ = sshd.Wait()
		logFile.Close()
		if t.Failed() {
			raw, _ := os.ReadFile(logPath)
			t.Logf("sshd log:\n%s", raw)
		}
	}()
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// swap the box's ssh for one that passes -p (psbx-ios finds ssh on PATH).
	realSSH, _ := exec.LookPath("ssh")
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(fmt.Sprintf("#!/bin/sh\nexec %s -p %d \"$@\"\n", realSSH, port)), 0o755); err != nil {
		t.Fatal(err)
	}
	oldShim, oldDir := shimDir, deviceDir
	shimDir, deviceDir = bin, root
	defer func() { shimDir, deviceDir = oldShim, oldDir }()
	req := DeviceAttachRequest{DeviceID: "race1", SSHUser: me, Host: "127.0.0.1"}
	if err := installIOSShims(req, clientKey); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(root, "race1.sock")
	defer func() {
		_ = exec.Command("ssh", "-o", "ControlPath="+sock, "-O", "exit", "psbx-device").Run()
		stopSSHMaster(sock)
	}()

	var wg sync.WaitGroup
	errs := make([]string, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := exec.Command("sh", filepath.Join(bin, "psbx-ios"), "ls")
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), "ran") {
				errs[i] = fmt.Sprintf("run %d: %v %s", i, err, out)
			} else if strings.Contains(string(out), "already exists") || strings.Contains(string(out), "ControlSocket") {
				errs[i] = fmt.Sprintf("run %d warned: %s", i, out)
			}
		}(i)
	}
	wg.Wait()
	for _, e := range errs {
		if e != "" {
			t.Error(e)
		}
	}
	if err := exec.Command("ssh", "-o", "ControlPath="+sock, "-O", "check", "psbx-device").Run(); err != nil {
		t.Fatalf("a master connection must be kept for the next psbx-ios: %v", err)
	}
	if raw, _ := os.ReadFile(logPath); strings.Count(string(raw), "Accepted publickey") != 1 {
		t.Errorf("eight concurrent psbx-ios must share one connection, but sshd accepted %d", strings.Count(string(raw), "Accepted publickey"))
	}
}

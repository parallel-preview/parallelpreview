package box

import (
	"fmt"
	"os/exec"
	"strings"
)

// DockerLogin logs the machine's Docker in with the tenant registry token control gives at claim, so the tenant can push/pull its own images.
func DockerLogin(server, username, password string) error {
	cmd := exec.Command("docker", "login", "--username", username, "--password-stdin", server)
	cmd.Stdin = strings.NewReader(password)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker login %s: %v: %s", server, err, strings.TrimSpace(string(out)))
	}
	return nil
}

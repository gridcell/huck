// Package remote runs huck commands on the server over SSH, or locally when
// the server is "local".
//
// It uses the system ssh client, so ~/.ssh/config, ssh-agent, ProxyJump and
// Tailscale SSH all work. Connections are multiplexed with ControlMaster.
package remote

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// DefaultBin is the path of the huck binary on the server.
const DefaultBin = "/var/lib/huck/bin/huck"

// Target is a server huck can run commands on.
type Target struct {
	Dest string // ssh destination, or "local"
	Bin  string // huck binary on the target
}

// New returns a target for the server string from huck.yml.
func New(dest string) (*Target, error) {
	t := &Target{Dest: dest, Bin: DefaultBin}
	if b := os.Getenv("HUCK_REMOTE_BIN"); b != "" {
		t.Bin = b
	}
	if t.Local() {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		t.Bin = exe
	}
	return t, nil
}

// Local reports whether commands run on this machine.
func (t *Target) Local() bool { return t.Dest == "local" || t.Dest == "localhost" }

func controlPath() string {
	home, err := os.UserHomeDir()
	if err == nil {
		if fi, err := os.Stat(filepath.Join(home, ".ssh")); err == nil && fi.IsDir() {
			return filepath.Join(home, ".ssh", "huck-%C")
		}
	}
	return filepath.Join(os.TempDir(), "huck-%C")
}

// SSHArgs returns the base ssh arguments (without the destination).
func SSHArgs(tty bool) []string {
	args := []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + controlPath(),
		"-o", "ControlPersist=60",
		"-o", "ServerAliveInterval=15",
	}
	// Extra options, e.g. HUCK_SSH_OPTS="-i ~/.ssh/deploy_key -p 2222".
	args = append(args, strings.Fields(os.Getenv("HUCK_SSH_OPTS"))...)
	if tty {
		args = append(args, "-t")
	} else {
		args = append(args, "-T")
	}
	return args
}

// Quote quotes a string for a POSIX shell.
func Quote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:@,+%", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func quoteAll(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = Quote(a)
	}
	return strings.Join(q, " ")
}

// Huck returns a command that runs `huck server <args>` on the target.
func (t *Target) Huck(tty bool, args ...string) *exec.Cmd {
	full := append([]string{t.Bin, "server"}, args...)
	if t.Local() {
		return exec.Command(full[0], full[1:]...)
	}
	return t.ssh(tty, quoteAll(full))
}

// Shell returns a command that runs a shell script on the target.
func (t *Target) Shell(tty bool, script string) *exec.Cmd {
	if t.Local() {
		return exec.Command("sh", "-c", script)
	}
	return t.ssh(tty, "sh -c "+Quote(script))
}

func (t *Target) ssh(tty bool, command string) *exec.Cmd {
	args := append(SSHArgs(tty), t.Dest, "--", command)
	return exec.Command("ssh", args...)
}

// CloseMaster ends the multiplexed connection, so the next command opens a
// fresh session (needed after the user is added to the docker group).
func (t *Target) CloseMaster() {
	if t.Local() {
		return
	}
	exec.Command("ssh", "-o", "ControlPath="+controlPath(), "-O", "exit", t.Dest).Run()
}

// Run runs a command attached to the current terminal and returns its error.
func Run(cmd *exec.Cmd) error {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// Output runs a command and returns stdout. stderr is included in errors.
func Output(cmd *exec.Cmd) ([]byte, error) {
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return out, fmt.Errorf("%s", msg)
	}
	return out, nil
}

// Info is what `huck server version` reports.
type Info struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	SHA256  string `json:"sha256"`
	DataDir string `json:"data_dir"`
}

// Info returns the version of huck on the target, or an error if it is not installed.
func (t *Target) Info() (*Info, error) {
	out, err := Output(t.Huck(false, "version", "--json"))
	if err != nil {
		return nil, err
	}
	var info Info
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, fmt.Errorf("unexpected output from huck on the server: %s", out)
	}
	return &info, nil
}

// Arch returns the server's Go architecture name from uname -m.
func (t *Target) Arch() (string, error) {
	out, err := Output(t.Shell(false, "uname -m"))
	if err != nil {
		return "", err
	}
	switch m := strings.TrimSpace(string(out)); m {
	case "x86_64", "amd64":
		return "amd64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("unsupported server architecture %s", m)
	}
}

// Upload copies a local file to path on the target and makes it executable.
func (t *Target) Upload(local, path string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	dir := filepath.Dir(path)
	cmd := t.Shell(false, fmt.Sprintf("mkdir -p %s && cat > %s.tmp && chmod +x %s.tmp && mv %s.tmp %s",
		Quote(dir), Quote(path), Quote(path), Quote(path), Quote(path)))
	cmd.Stdin = f
	_, err = Output(cmd)
	return err
}

// FileSHA256 returns the hex SHA-256 of a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

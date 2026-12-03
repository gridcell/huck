package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gridcell/huck/internal/remote"
	"github.com/gridcell/huck/internal/ui"
)

func uiCmd() *cobra.Command {
	var binary string
	var noOpen bool
	var port int
	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Open the web dashboard for the server",
		Long: `Start the dashboard on the server and open it through an SSH tunnel.
The dashboard listens on localhost on the server only and needs a token that
huck passes to your browser. It stops when you press Ctrl-C.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			t, _, err := target()
			if err != nil {
				return err
			}
			if _, err := ensureBinary(t, binary); err != nil {
				return err
			}
			srv := t.Huck(false, "ui")
			srv.Stderr = os.Stderr
			stdin, err := srv.StdinPipe()
			if err != nil {
				return err
			}
			stdout, err := srv.StdoutPipe()
			if err != nil {
				return err
			}
			if err := srv.Start(); err != nil {
				return err
			}
			defer func() { stdin.Close(); srv.Wait() }()

			var ready ui.Ready
			line, err := bufio.NewReader(stdout).ReadBytes('\n')
			if err != nil || json.Unmarshal(line, &ready) != nil {
				return fmt.Errorf("dashboard did not start on the server")
			}

			localPort := ready.Port
			if !t.Local() {
				localPort = port
				if localPort == 0 {
					localPort = freePort(ready.Port)
				}
				tunnel := exec.Command("ssh", append(remote.SSHArgs(false), "-N",
					"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", localPort, ready.Port), t.Dest)...)
				tunnel.Stderr = os.Stderr
				if err := tunnel.Start(); err != nil {
					return fmt.Errorf("open SSH tunnel: %w", err)
				}
				defer tunnel.Process.Kill()
				if !tunnelUp(localPort) {
					return fmt.Errorf("the SSH tunnel to the dashboard did not open. Check that sshd on the server allows port forwarding (AllowTcpForwarding yes)")
				}
			}

			url := fmt.Sprintf("http://127.0.0.1:%d/?token=%s", localPort, ready.Token)
			fmt.Printf("dashboard: %s\npress Ctrl-C to stop\n", url)
			if !noOpen {
				openBrowser(url)
			}
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
			<-sig
			fmt.Println()
			return nil
		},
	}
	cmd.Flags().StringVar(&binary, "binary", "", "huck binary to install on the server (for cross-platform dev builds)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "do not open a browser")
	cmd.Flags().IntVar(&port, "port", 0, "local port for the tunnel (default: any free port)")
	return cmd
}

// tunnelUp waits up to 10 seconds for the dashboard to answer through the tunnel.
func tunnelUp(port int) bool {
	client := &http.Client{Timeout: 2 * time.Second}
	for i := 0; i < 20; i++ {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
		if err == nil {
			resp.Body.Close()
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

// freePort returns preferred if it is free locally, otherwise any free port.
func freePort(preferred int) int {
	if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", preferred)); err == nil {
		ln.Close()
		return preferred
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return preferred
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Start()
}

//go:build darwin

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

const maxMessage = 32 << 20

var offline = errors.New("no active bridge; run codexx bridge start")

// Only wrap the long-lived server. Preserve explicit transports, probes
// and subcommands including app-server daemon management.
func serverArgs(args []string) bool {
	server := false
	for i := 0; i < len(args); i++ {
		flag, _, inline := strings.Cut(args[i], "=")
		switch flag {
		case "--plugin-mcp-launch-cwd", "--mcp-launch-cwd":
			// Desktop 0.179 passes plugin/server, tool/executable and cwd.
			if inline || i+3 >= len(args) {
				return false
			}
			i += 3
		case "-c", "--config", "--log-dir", "--enable", "--disable", "--code-mode-host", "--startup-client-info", "--cloud-skills-snapshot":
			if !inline {
				i++
			}
		case "--startup-sign-out", "--startup-oauth", "--help", "-h", "-V", "--version", "--listen", "--stdio", "--print-startup-config":
			return false
		case "app-server":
			if server {
				return false
			}
			server = true
		default:
			if !strings.HasPrefix(flag, "-") {
				return false
			}
		}
	}
	return server
}

// Short paths stay within Darwin's sockaddr_un limit. Check ownership
// of both the private discovery directory and the real socket.
func root() string {
	hash := sha256.Sum256([]byte(codexHome()))
	return fmt.Sprintf("/tmp/codexx-%d-%x", os.Getuid(), hash[:6])
}

func codexHome() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		home = filepath.Join(os.Getenv("HOME"), ".codex")
	}
	// A fresh CODEX_HOME may only appear after the server starts.
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	} else if parent, err := filepath.EvalSymlinks(filepath.Dir(home)); err == nil {
		home = filepath.Join(parent, filepath.Base(home))
	}
	return home
}

func ensureLocalServer(cli string) error {
	sock := filepath.Join(codexHome(), "app-server-control", "app-server-control.sock")
	if ws, err := connect(sock); err == nil {
		ws.Close()
		return nil
	}
	cmd := exec.Command(cli, "app-server", "daemon", "start")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("start local Codex daemon: %w", err)
	}
	return nil
}

func private(path string, kind os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode().Type() != kind || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
		return fmt.Errorf("unsafe path %s (expected private, user-owned entry)", path)
	}
	return nil
}

// Codex 0.178 redirects even short Unix paths to a private daemon directory.
func checkSocket(path string) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if err = private(filepath.Dir(real), os.ModeDir); err != nil {
		return err
	}
	return private(real, os.ModeSocket)
}

func connect(path string) (*websocket.Conn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: time.Second, NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	ws, _, err := dialer.Dial("ws://localhost/rpc", nil)
	return ws, err
}

func discover() (string, error) {
	base := root()
	if err := private(base, os.ModeDir); err != nil {
		if os.IsNotExist(err) {
			return "", offline
		}
		return "", err
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return "", err
	}
	found := ""
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "server-") {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		sock := filepath.Join(dir, "app.sock")
		if private(dir, os.ModeDir) != nil || checkSocket(sock) != nil {
			continue
		}
		c, e := connect(sock)
		if e != nil {
			continue
		}
		c.Close()
		if found != "" {
			return "", errors.New("multiple active bridges; quit the extra Desktop instance")
		}
		found = sock
	}
	if found == "" {
		return "", offline
	}
	return found, nil
}

func bridge(cli string, args []string) error {
	base := root()
	if err := os.Mkdir(base, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	if err := private(base, os.ModeDir); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(base, "server-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// Desktop must remain the direct parent of the signed Codex server.
	// Hand its stdio to a side process, then exec the server in this PID.
	self, err := os.Executable()
	if err != nil {
		return err
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer null.Close()
	control, ready, err := os.Pipe()
	if err != nil {
		return err
	}
	defer control.Close()
	defer ready.Close()
	// The relay waits for EOF on exec. Pass the parent PID and the socket
	// directory privately, never as user-supplied command-line arguments.
	if _, err := fmt.Fprintln(ready, os.Getpid(), dir); err != nil {
		return err
	}
	helper := exec.Command(self, "--codexx-relay")
	helper.ExtraFiles = []*os.File{control}
	helper.Stdin, helper.Stdout, helper.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := helper.Start(); err != nil {
		return err
	}
	// Successful exec never returns. On failure the relay is still waiting
	// for EOF, so it cannot mistake the launcher for the server.
	defer func() {
		helper.Process.Kill()
		helper.Wait()
	}()
	if err := syscall.Dup2(int(null.Fd()), 0); err != nil {
		return err
	}
	if err := syscall.Dup2(2, 1); err != nil {
		return err
	}
	return replace(cli, append(args, "--listen", "unix://"+filepath.Join(dir, "app.sock")))
}

func runRelay() error {
	control := os.NewFile(3, "bridge-control")
	info, err := control.Stat()
	if err != nil || info.Mode().Type() != os.ModeNamedPipe {
		return errors.New("missing bridge control pipe")
	}
	data, err := io.ReadAll(io.LimitReader(control, 512))
	control.Close()
	if err != nil {
		return err
	}
	var parent int
	var dir string
	if _, err := fmt.Sscan(string(data), &parent, &dir); err != nil ||
		parent <= 1 || filepath.Dir(dir) != root() || !strings.HasPrefix(filepath.Base(dir), "server-") {
		return errors.New("invalid bridge control message")
	}
	if err := private(dir, os.ModeDir); err != nil {
		return err
	}
	sock := filepath.Join(dir, "app.sock")
	defer os.Remove(dir)
	defer os.Remove(sock)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	defer cancel()
	// Only signal our own server. A dead parent reparents us to launchd.
	defer func() {
		if os.Getppid() == parent {
			syscall.Kill(parent, syscall.SIGTERM)
		}
	}()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-deadline.C:
			return errors.New("Desktop server startup timed out")
		case <-ticker.C:
			if os.Getppid() != parent {
				return nil
			}
			if err := checkSocket(sock); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
			ws, err := connect(sock)
			if err != nil {
				continue
			}
			defer ws.Close()
			result := make(chan error, 2)
			go func() { result <- send(ws, os.Stdin) }()
			go func() { result <- receive(ws, os.Stdout) }()
			select {
			case <-ctx.Done():
				return nil
			case err := <-result:
				if os.Getppid() != parent {
					return nil
				}
				return err
			}
		}
	}
}

func send(ws *websocket.Conn, r io.Reader) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 65536), maxMessage)
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		if err := ws.WriteMessage(websocket.TextMessage, scanner.Bytes()); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func receive(ws *websocket.Conn, w io.Writer) error {
	ws.SetReadLimit(maxMessage)
	for {
		kind, data, err := ws.ReadMessage()
		if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
			return nil
		}
		if err != nil {
			return err
		}
		if kind != websocket.TextMessage {
			return errors.New("expected a text frame from Codex")
		}
		if _, err = w.Write(append(data, '\n')); err != nil {
			return err
		}
	}
}

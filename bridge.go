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
	sock := filepath.Join(dir, "app.sock")
	child := exec.Command(cli, append(args, "--listen", "unix://"+sock)...)
	child.Stdout, child.Stderr = os.Stderr, os.Stderr
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	defer cancel()
	if err = child.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	var childErr error
	go func() { childErr = child.Wait(); close(done) }()
	defer func() {
		select {
		case <-done:
			return
		default:
		}
		child.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			child.Process.Kill()
			<-done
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
		case <-done:
			if ctx.Err() != nil {
				return nil
			}
			// No input consumed yet. Preserve Desktop on incompatible CLI upgrades.
			fmt.Fprintln(os.Stderr, "codexx: bridge unavailable, launching native server")
			os.RemoveAll(dir)
			return replace(cli, args)
		case <-deadline.C:
			return errors.New("Desktop server startup timed out")
		case <-ticker.C:
			if err := checkSocket(sock); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
			ws, e := connect(sock)
			if e != nil {
				continue
			}
			defer ws.Close()
			result := make(chan error, 2)
			go func() { result <- send(ws, os.Stdin) }()
			go func() { result <- receive(ws, os.Stdout) }()
			select {
			case <-ctx.Done():
				return nil
			case <-done:
				return childErr
			case err := <-result:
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

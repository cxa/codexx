//go:build darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		args                      string
		interactive, cd, conflict bool
	}{
		{"", true, false, false}, {"resume --last", true, false, false}, {"fork -C /tmp", true, true, false},
		{"-c exec resume --cd=/tmp", true, true, false}, {"-m model exec --remote foo", false, false, false},
		{"--help", false, false, false}, {"-- --remote", true, false, false}, {"app-server daemon start", false, false, false},
		{"--no-daemon", false, false, true}, {"resume --remote=unix://", false, false, true}, {"-C", false, false, true},
	} {
		t.Run(tc.args, func(t *testing.T) {
			interactive, cd, err := classify(strings.Fields(tc.args))
			if interactive != tc.interactive || cd != tc.cd || (err != nil) != tc.conflict {
				t.Fatalf("got %v %v %v", interactive, cd, err)
			}
		})
	}
}

func TestServerArgs(t *testing.T) {
	for args, want := range map[string]bool{
		"app-server --plugin-mcp-launch-cwd plugin tool /tmp --mcp-launch-cwd node /bin/node /tmp --mcp-launch-cwd other /bin/other /tmp": true,
		"app-server --mcp-launch-cwd node /bin/node":                                         false,
		"app-server --mcp-launch-cwd node /bin/node /tmp --listen stdio://":                  false,
		"app-server --startup-oauth":                                                         false,
		"app-server --startup-sign-out":                                                      false,
		"app-server --log-dir /tmp":                                                          true,
		"-c features.code_mode_host=true app-server --analytics-default-enabled -c foo=true": true,
		"app-server --startup-client-info {}":                                                true, "app-server --print-startup-config": false,
		"app-server daemon version": false, "app-server --listen=unix://": false,
		"app-server --stdio": false, "--version": false, "-c app-server": false,
	} {
		if serverArgs(strings.Fields(args)) != want {
			t.Errorf("wrong routing for %s", args)
		}
	}
}

func TestSocketPermissions(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "codexx-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	link := filepath.Join(dir, "link")
	must(t, os.Symlink(sock, link))
	must(t, os.Chmod(sock, 0600))
	must(t, checkSocket(link))
	must(t, os.Chmod(sock, 0666))
	if checkSocket(link) == nil {
		t.Fatal("accepted public socket")
	}
	must(t, os.Chmod(sock, 0600))
	must(t, os.Chmod(dir, 0755))
	if checkSocket(link) == nil {
		t.Fatal("accepted public directory")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDesktopUsesTerminalCLI(t *testing.T) {
	root := t.TempDir()
	app := filepath.Join(root, "ChatGPT.app")
	bundled := filepath.Join(app, "Contents", "Resources", "codex")
	must(t, os.MkdirAll(filepath.Dir(bundled), 0755))
	must(t, os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), nil, 0644))
	must(t, os.WriteFile(bundled, nil, 0755))
	stable := filepath.Join(root, "codex")
	must(t, os.WriteFile(stable, nil, 0755))
	t.Setenv("CODEXX_APP", app)
	t.Setenv("PATH", root)
	got, cli, err := desktop()
	must(t, err)
	if got != app || cli != stable {
		t.Fatalf("expected terminal CLI, got %s %s", got, cli)
	}
	// A later launch should follow PATH even if the previous CLI still exists.
	next := filepath.Join(t.TempDir(), "codex")
	must(t, os.WriteFile(next, nil, 0755))
	t.Setenv("PATH", filepath.Dir(next))
	_, cli, err = desktop()
	must(t, err)
	if cli != next {
		t.Fatalf("expected updated CLI %s, got %s", next, cli)
	}
	must(t, os.Remove(next))
	if _, _, err := desktop(); err == nil {
		t.Fatal("silently fell back to bundled CLI")
	}
}

// A working WebSocket alone does not prove Desktop can authenticate app tools.
// Even on early startup failure the CLI must have the PID Desktop launched.
func TestDesktopServerExec(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	defer os.Remove(root())
	bin := filepath.Join(home, "codexx")
	must(t, exec.Command("go", "build", "-o", bin, ".").Run())
	cli := filepath.Join(home, "codex")
	must(t, os.WriteFile(cli, []byte(`#!/bin/sh
echo "$$" > "$CODEX_HOME/pid"
echo "server diagnostic"
exit 42
`), 0700))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "app-server")
	cmd.Env = []string{"CODEX_HOME=" + home, "CODEXX_DESKTOP_CLI=" + cli}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Run(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 42 {
		t.Fatalf("server exit: %v (%s)", err, stderr.String())
	}
	pid, err := os.ReadFile(filepath.Join(home, "pid"))
	must(t, err)
	if strings.TrimSpace(string(pid)) != strconv.Itoa(cmd.Process.Pid) {
		t.Fatalf("server PID %s, expected %d", pid, cmd.Process.Pid)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "server diagnostic") {
		t.Fatalf("server output leaked into Desktop protocol: stdout %q stderr %q", stdout.String(), stderr.String())
	}
	checkRelayCleanup(t)
}

func checkRelayCleanup(t *testing.T) {
	t.Helper()
	// The relay can observe the server exit just after Desktop does.
	deadline := time.Now().Add(3 * time.Second)
	for {
		entries, err := os.ReadDir(root())
		must(t, err)
		if len(entries) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stale bridge entries: %v", entries)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Exercise both sides against the terminal CLI without launching the GUI,
// authenticating, starting a turn or touching the user's Codex home.
func TestNative(t *testing.T) {
	if os.Getenv("CODEXX_TEST_NATIVE") != "1" {
		t.Skip("set CODEXX_TEST_NATIVE=1 to test the installed Codex CLI")
	}
	_, cli, err := desktop()
	must(t, err)
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	must(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider='stub'\nmodel='gpt-5'\n[model_providers.stub]\nname='stub'\nbase_url='http://127.0.0.1:1/v1'\n"), 0600))
	defer os.Remove(root())
	bin := filepath.Join(t.TempDir(), "codexx")
	must(t, exec.Command("go", "build", "-o", bin, ".").Run())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-c", "features.code_mode_host=true", "app-server", "--analytics-default-enabled",
		"-c", "features.statsig_gates=true", "-c", "features.secret_auth_storage=true",
		"-c", "plugins.codex-app-tools@openai-bundled.mcp_servers.codex_app.enabled=true",
		"--plugin-mcp-launch-cwd", "test@local", "test", home,
		"--mcp-launch-cwd", "test", "/usr/bin/true", home)
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CODEX_HOME=" + home, "CODEXX_DESKTOP_CLI=" + cli}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	defer func() {
		in.Close()
		must(t, cmd.Wait())
		checkRelayCleanup(t)
		if _, err := discover(); !errors.Is(err, offline) {
			t.Errorf("cleanup failed: %v", err)
		}
	}()
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	type msg = map[string]any
	init := msg{"id": 1, "method": "initialize", "params": msg{"clientInfo": msg{"name": "codexx_test", "version": "1"}, "capabilities": msg{"experimentalApi": true}}}
	ready := msg{"method": "initialized"}
	reply := func(read func(any) error, id float64) msg {
		t.Helper()
		for {
			var m msg
			must(t, read(&m))
			if m["id"] == id {
				if m["error"] != nil {
					t.Fatal(m["error"])
				}
				return m["result"].(msg)
			}
		}
	}
	must(t, enc.Encode(init))
	agent := reply(dec.Decode, 1)["userAgent"].(string)
	output, err := exec.Command("codex", "--version").Output()
	must(t, err)
	want := strings.TrimPrefix(strings.TrimSpace(string(output)), "codex-cli ")
	if !strings.Contains(agent, "/"+want+" ") {
		t.Fatalf("backend %q does not match CLI %q", agent, want)
	}
	t.Logf("CLI %s, backend %s", want, agent)
	must(t, enc.Encode(ready))
	path, err := discover()
	must(t, err)
	ws, err := connect(path)
	must(t, err)
	defer ws.Close()
	must(t, ws.SetReadDeadline(time.Now().Add(10*time.Second)))
	must(t, ws.WriteJSON(init))
	reply(ws.ReadJSON, 1)
	must(t, ws.WriteJSON(ready))
	must(t, ws.WriteJSON(msg{"id": 2, "method": "thread/start", "params": msg{"cwd": home}}))
	id := reply(ws.ReadJSON, 2)["thread"].(msg)["id"].(string)
	must(t, ws.WriteJSON(msg{"id": 3, "method": "thread/name/set", "params": msg{"threadId": id, "name": "codexx test"}}))
	reply(ws.ReadJSON, 3)
	must(t, enc.Encode(msg{"id": 4, "method": "thread/resume", "params": msg{"threadId": id, "excludeTurns": true}}))
	if got := reply(dec.Decode, 4)["thread"].(msg)["id"]; got != id {
		t.Fatalf("resumed %v instead of %v", got, id)
	}
}

func TestRecursiveCLI(t *testing.T) {
	self, err := os.Executable()
	must(t, err)
	link := filepath.Join(t.TempDir(), "codex")
	must(t, os.Symlink(self, link))
	if checkCLI(link) == nil {
		t.Fatal("accepted a symlink to the wrapper")
	}
}

func TestFreshHome(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "codexx-home-")
	must(t, err)
	defer os.RemoveAll(dir)
	home := filepath.Join(dir, "new")
	t.Setenv("CODEX_HOME", home)
	before := root()
	must(t, os.Mkdir(home, 0700))
	if before != root() {
		t.Fatal("creating CODEX_HOME changed the socket directory")
	}
}

func TestDiscoveryRejectsUnsafeRoot(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	base := root()
	must(t, os.Symlink(t.TempDir(), base))
	defer os.Remove(base)
	if _, err := discover(); err == nil || errors.Is(err, offline) {
		t.Fatal("trusted a symlink as discovery root")
	}
}

// Finder is a running application in a normal graphical Mac session. Use
// its registration to exercise the already-open branch without opening it.
func TestAlreadyRunningDesktop(t *testing.T) {
	app := "/System/Library/CoreServices/Finder.app"
	if !desktopRunning(app) {
		t.Skip("requires a running Finder")
	}
	t.Setenv("CODEXX_APP", app)
	t.Setenv("CODEX_HOME", t.TempDir())
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0700))
	t.Setenv("PATH", dir)
	if _, err := resolve(false); !errors.Is(err, unbridged) {
		t.Fatalf("unexpected probe result: %v", err)
	}
	if _, err := waitForBridge(0, unbridged); !errors.Is(err, unbridged) {
		t.Fatalf("unexpected timeout result: %v", err)
	}
}

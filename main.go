//go:build darwin

package main

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

//go:embed LICENSE
var license string

//go:embed THIRD_PARTY_NOTICES
var notices string

const usage = `codexx — share Codex Desktop's running sessions on macOS

  codexx [flags] [prompt]       Launch the official CLI on Desktop
  codexx resume [id]            Resume a session on Desktop
  codexx bridge enable          Register Desktop sharing at login
  codexx bridge disable         Remove registration and opt out of auto-setup
  codexx bridge start           Start Desktop with the bridge
  codexx bridge socket          Print the active Unix socket path
  codexx bridge status          Check the bridge without starting Desktop
  codexx bridge version         Print the wrapper version
  codexx bridge licenses        Show third-party notices
  codexx --help                 Show official Codex options

If Desktop is running without the bridge, sessions stay local.
Quit Desktop and run codexx again for Desktop sharing.
Set CODEXX_APP to a custom .app path. Use plain codex for standalone mode.`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "codexx:", err)
		if errors.Is(err, unbridged) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "--codexx-relay" {
		return runRelay()
	}
	auto := os.Getenv("CODEXX_AUTO_BRIDGE") == "1"
	os.Unsetenv("CODEXX_AUTO_BRIDGE")
	// Launch Services scopes these variables to the app. The actual backend
	// and all of its descendants must not recursively invoke the shim.
	if cli := os.Getenv("CODEXX_DESKTOP_CLI"); cli != "" {
		os.Unsetenv("CODEXX_DESKTOP_CLI")
		os.Unsetenv("CODEX_CLI_PATH")
		os.Setenv("CODEX_APP_RUNTIME_CLI_PATH", cli)
		if !serverArgs(args) {
			return replace(cli, args)
		}
		if err := checkCLI(cli); err != nil {
			return err
		}
		return bridge(cli, args)
	}
	if len(args) > 0 && args[0] == "bridge" {
		if len(args) == 1 || (len(args) == 2 && (args[1] == "--help" || args[1] == "-h" || args[1] == "help")) {
			fmt.Println(usage)
			return nil
		}
		if len(args) == 2 {
			switch args[1] {
			case "enable", "disable", "register":
				return configureLogin(args[1])
			case "version":
				fmt.Println("codexx", version)
				return nil
			case "licenses":
				fmt.Println(license + "\n" + notices)
				return nil
			}
		}
		if len(args) != 2 || (args[1] != "start" && args[1] != "socket" && args[1] != "status") {
			return errors.New("try codexx bridge --help")
		}
		path, err := resolve(args[1] == "start")
		if err != nil {
			return err
		}
		if args[1] == "socket" {
			fmt.Println(path)
		} else {
			fmt.Println("Desktop connected at", path)
		}
		return nil
	}
	cli, err := exec.LookPath("codex")
	if err != nil {
		return err
	}
	interactive, cd, err := classify(args)
	if err != nil {
		return err
	}
	if !interactive {
		return replace(cli, args)
	}
	if err := checkCLI(cli); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if auto {
		if err := configureLogin("auto"); err != nil {
			fmt.Fprintln(os.Stderr, "codexx: login registration:", err)
		}
	}
	path, err := resolve(true)
	if errors.Is(err, unbridged) {
		fmt.Fprintln(os.Stderr, "codexx: using local Codex only. Quit Desktop and relaunch via codexx to share sessions.")
		// An empty Unix address targets the CLI's managed local server.
		// Keep thread discovery and resume on the same server as the TUI.
		path, err = "", ensureLocalServer(cli)
	}
	if err != nil {
		return err
	}
	flags := []string{"--remote", "unix://" + path}
	if !cd {
		flags = append(flags, "-C", cwd)
	}
	return replace(cli, append(flags, args...))
}

func checkCLI(cli string) error {
	path, err := os.Executable()
	if err != nil {
		return err
	}
	self, err := os.Stat(path)
	if err != nil {
		return err
	}
	target, err := os.Stat(cli)
	if err != nil {
		return err
	}
	if os.SameFile(self, target) {
		return errors.New("codex resolves to codexx itself")
	}
	return nil
}

func replace(cli string, args []string) error {
	if err := checkCLI(cli); err != nil {
		return err
	}
	return syscall.Exec(cli, append([]string{cli}, args...), os.Environ())
}

// Only interactive requests can join Desktop. Skip option values before
// identifying the subcommand, and leave literal text after -- alone.
func classify(args []string) (interactive, cd bool, err error) {
	command := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		flag, _, inline := strings.Cut(a, "=")
		switch flag {
		case "--version", "-V", "-h", "--help":
			return false, false, nil
		case "--remote", "--remote-auth-token-env", "--no-daemon", "--cloud":
			return false, false, fmt.Errorf("%s conflicts with Desktop sharing; use plain codex", flag)
		case "-C", "--cd":
			cd = true
		case "-c", "--config", "--enable", "--disable", "--env", "-i", "--image", "-m", "--model", "-p", "--profile", "-s", "--sandbox", "--add-dir", "-a", "--ask-for-approval":
		default:
			if strings.HasPrefix(a, "-C") {
				cd = true
			}
			if command == "" && !strings.HasPrefix(a, "-") {
				command = a
				switch a {
				case "exec", "e", "review", "login", "logout", "mcp", "plugin", "app-server", "remote-control", "app", "completion", "update", "doctor", "sandbox", "debug", "queue", "archive", "delete", "migrate-rollouts", "migrate-nfs-db", "unarchive", "exec-server", "features", "help":
					return false, false, nil
				}
			}
			continue
		}
		if !inline {
			i++
			if i >= len(args) {
				return false, false, fmt.Errorf("%s requires a value", flag)
			}
		}
	}
	return true, cd, nil
}

func desktop() (string, string, error) {
	// Resolve codex in the terminal before crossing Launch Services. The GUI
	// has a different PATH and its bundled server may be a prerelease.
	cli, err := exec.LookPath("codex")
	if err != nil {
		return "", "", err
	}
	if err := checkCLI(cli); err != nil {
		return "", "", err
	}
	apps := []string{"/Applications/ChatGPT.app", "/Applications/Codex.app"}
	if path := os.Getenv("CODEXX_APP"); path != "" {
		apps = []string{path}
	}
	for _, app := range apps {
		root, err := filepath.Abs(app)
		if err != nil {
			return "", "", err
		}
		if info, err := os.Stat(filepath.Join(root, "Contents/Info.plist")); err == nil && info.Mode().IsRegular() {
			return root, cli, nil
		}
	}
	return "", "", errors.New("cannot find Desktop; set CODEXX_APP")
}

var unbridged = errors.New("Desktop is running without a bridge for this Codex home; quit Desktop and start it via codexx")

func desktopRunning(app string) bool {
	out, err := exec.Command("/usr/bin/lsappinfo", "find", "bundlepath="+app).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "ASN:")
}

func waitForBridge(timeout time.Duration, missing error) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		path, err := discover()
		if !errors.Is(err, offline) {
			return path, err
		}
		if time.Now().After(deadline) {
			return "", missing
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func resolve(start bool) (string, error) {
	path, err := discover()
	if !errors.Is(err, offline) {
		return path, err
	}
	app, cli, err := desktop()
	if err != nil {
		if !start {
			return "", offline
		}
		return "", err
	}
	// Launch Services cannot add environment variables to a running app.
	// A concurrent launch may still be bringing up its socket.
	if desktopRunning(app) {
		if !start {
			return "", unbridged
		}
		return waitForBridge(2*time.Second, unbridged)
	}
	if !start {
		return "", offline
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	args := []string{"-g", "--env", "CODEX_CLI_PATH=" + self, "--env", "CODEXX_DESKTOP_CLI=" + cli}
	if home := os.Getenv("CODEX_HOME"); home != "" {
		if !filepath.IsAbs(home) {
			return "", errors.New("set CODEX_HOME to an absolute path")
		}
		args = append(args, "--env", "CODEX_HOME="+home)
	}
	cmd := exec.Command("/usr/bin/open", append(args, app)...)
	// Another process can open Desktop between the check and our request.
	output, err := cmd.CombinedOutput()
	if err != nil {
		if desktopRunning(app) {
			return waitForBridge(2*time.Second, unbridged)
		}
		return "", fmt.Errorf("launch Desktop: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return waitForBridge(15*time.Second, errors.New("Desktop started but the bridge did not become ready"))
}

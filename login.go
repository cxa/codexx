//go:build darwin

package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	loginLabel  = "com.github.cxa.codexx"
	cliVariable = "CODEX_CLI_PATH"
	shimHeader  = "#!/bin/sh\n# Managed by codexx\n"
	plistHeader = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!-- Managed by codexx -->\n"
)

type loginConfig struct {
	shim, plist, disabled string
	ctl                   func(...string) (string, error)
}

func loginFiles(home string) loginConfig {
	dir := filepath.Join(home, "Library", "Application Support", "codexx")
	return loginConfig{
		shim:     filepath.Join(dir, "desktop-cli"),
		plist:    filepath.Join(home, "Library", "LaunchAgents", loginLabel+".plist"),
		disabled: filepath.Join(dir, "disabled"),
		ctl: func(args ...string) (string, error) {
			out, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
			if err != nil {
				return "", fmt.Errorf("launchctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
			}
			return strings.TrimSuffix(string(out), "\n"), nil
		},
	}
}

// Do not follow or overwrite an unrelated file, even on uninstall.
func ownedFile(path, header string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode().IsRegular() {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if bytes.HasPrefix(data, []byte(header)) {
			return string(data), nil
		}
	}
	return "", fmt.Errorf("unexpected file at %s; leaving it unchanged", path)
}

func writeLoginFile(path, data string, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".codexx-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Chmod(f.Name(), mode); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func loginPlist(self string) string {
	var path bytes.Buffer
	xml.EscapeText(&path, []byte(self))
	return plistHeader + fmt.Sprintf(`<plist version="1.0">
<dict>
 <key>Label</key><string>%s</string>
 <key>ProgramArguments</key>
 <array><string>%s</string><string>bridge</string><string>register</string></array>
 <key>LimitLoadToSessionType</key><string>Aqua</string>
 <key>RunAtLoad</key><true/>
</dict>
</plist>
`, loginLabel, path.String())
}

func (c loginConfig) register() error {
	shim, err := ownedFile(c.shim, shimHeader)
	if err != nil || shim == "" {
		return err
	}
	value, err := c.ctl("getenv", cliVariable)
	if err != nil || value == c.shim {
		return err
	}
	if value != "" {
		return fmt.Errorf("%s already configured; leaving it unchanged", cliVariable)
	}
	_, err = c.ctl("setenv", cliVariable, c.shim)
	return err
}

func (c loginConfig) enable(self, cli string, auto bool) error {
	disabled, err := ownedFile(c.disabled, "codexx disabled\n")
	if err != nil || auto && disabled != "" {
		return err
	}
	if !filepath.IsAbs(self) || !filepath.IsAbs(cli) {
		return errors.New("login registration requires absolute executable paths")
	}
	oldShim, err := ownedFile(c.shim, shimHeader)
	if err != nil {
		return err
	}
	oldPlist, err := ownedFile(c.plist, plistHeader)
	if err != nil {
		return err
	}
	value, err := c.ctl("getenv", cliVariable)
	if err != nil {
		return err
	}
	if value != "" && value != c.shim {
		return fmt.Errorf("%s already configured; leaving it unchanged", cliVariable)
	}
	if local := os.Getenv(cliVariable); local != "" && local != c.shim {
		return fmt.Errorf("%s is set in this shell; leaving it unchanged", cliVariable)
	}
	// Only the shim gets the backend marker. Exporting it to all GUI processes
	// would turn ordinary terminal invocations into server invocations.
	script := shimHeader + "export CODEXX_DESKTOP_CLI=" + shellQuote(cli) + "\nexec " + shellQuote(self) + " \"$@\"\n"
	if oldShim != script {
		if err = writeLoginFile(c.shim, script, 0700); err != nil {
			return err
		}
	}
	if plist := loginPlist(self); oldPlist != plist {
		if err = writeLoginFile(c.plist, plist, 0600); err != nil {
			return err
		}
	}
	if err = c.register(); err != nil {
		return err
	}
	if disabled != "" {
		return os.Remove(c.disabled)
	}
	return nil
}

func (c loginConfig) disable() error {
	for path, header := range map[string]string{c.shim: shimHeader, c.plist: plistHeader, c.disabled: "codexx disabled\n"} {
		if _, err := ownedFile(path, header); err != nil {
			return err
		}
	}
	if err := writeLoginFile(c.disabled, "codexx disabled\n", 0600); err != nil {
		return err
	}
	// A login job can remain registered after its one-shot process exits.
	job := fmt.Sprintf("gui/%d/%s", os.Getuid(), loginLabel)
	if info, err := c.ctl("print", job); err == nil && strings.Contains(info, "path = "+c.plist+"\n") {
		if _, err := c.ctl("bootout", job); err != nil {
			return err
		}
	}
	value, err := c.ctl("getenv", cliVariable)
	if err != nil {
		return err
	}
	if value == c.shim {
		if _, err = c.ctl("unsetenv", cliVariable); err != nil {
			return err
		}
	}
	for _, path := range []string{c.plist, c.shim} {
		if err = os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func configureLogin(action string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	c := loginFiles(home)
	switch action {
	case "disable":
		return c.disable()
	case "register":
		return c.register()
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cli, err := exec.LookPath("codex")
	if err != nil {
		return err
	}
	if err = checkCLI(cli); err != nil {
		return err
	}
	return c.enable(self, cli, action == "auto")
}

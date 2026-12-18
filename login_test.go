//go:build darwin

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testLogin(t *testing.T) (loginConfig, *string) {
	t.Helper()
	t.Setenv(cliVariable, "")
	c := loginFiles(t.TempDir())
	var value string
	c.ctl = func(args ...string) (string, error) {
		if args[0] == "print" {
			return "", nil
		}
		if args[1] != cliVariable {
			t.Fatal(args)
		}
		switch args[0] {
		case "getenv":
			return value, nil
		case "setenv":
			value = args[2]
		case "unsetenv":
			value = ""
		default:
			t.Fatal(args)
		}
		return "", nil
	}
	return c, &value
}

func TestLoginLifecycle(t *testing.T) {
	c, value := testLogin(t)
	self := filepath.Join(t.TempDir(), "codexx ' & < >")
	cli := "/tmp/it's a CLI"
	must(t, os.WriteFile(self, []byte("#!/bin/sh\nprintf '%s|%s' \"$CODEXX_DESKTOP_CLI\" \"$1\"\n"), 0700))
	must(t, c.enable(self, cli, true))
	must(t, c.enable(self, cli, true))
	if *value != c.shim {
		t.Fatal("missing login override")
	}
	must(t, exec.Command("/usr/bin/plutil", "-lint", c.plist).Run())
	out, err := exec.Command(c.shim, "a $test").Output()
	must(t, err)
	if string(out) != cli+"|a $test" {
		t.Fatalf("invalid forwarded arguments %q", out)
	}
	*value = ""
	must(t, c.register())
	if *value != c.shim {
		t.Fatal("failed login restoration")
	}
	must(t, c.disable())
	must(t, c.enable(self, cli, true))
	if *value != "" {
		t.Fatal("auto-setup ignored opt-out")
	}
	for _, file := range []string{c.shim, c.plist} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal(file)
		}
	}
	must(t, c.enable(self, cli, false))
	if *value != c.shim {
		t.Fatal("explicit enable failed")
	}
	*value = "/other"
	must(t, c.disable())
	if *value != "/other" {
		t.Fatal("removed external override")
	}
}

func TestLoginConflict(t *testing.T) {
	c, value := testLogin(t)
	*value = "/existing"
	if err := c.enable("/wrapper", "/cli", true); err == nil {
		t.Fatal("accepted existing override")
	}
	if *value != "/existing" {
		t.Fatal("overwrote existing override")
	}
	*value = ""
	must(t, writeLoginFile(c.plist, "unrelated", 0600))
	if err := c.enable("/wrapper", "/cli", true); err == nil {
		t.Fatal("replaced unrelated plist")
	}
	if err := c.disable(); err == nil {
		t.Fatal("deleted unrelated plist")
	}
	data, err := os.ReadFile(c.plist)
	must(t, err)
	if strings.TrimSpace(string(data)) != "unrelated" {
		t.Fatal(string(data))
	}
}

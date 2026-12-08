package web

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeExitStub writes an executable named name that is discoverable through
// exec.LookPath but immediately exits with code. This reproduces the Microsoft
// Store app execution alias stubs shipped on Windows (exit 9009, "Python was
// not found") without depending on the host actually having them.
func writeExitStub(t *testing.T, dir, name string, code int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		path := filepath.Join(dir, name+".bat")
		content := "@echo off\r\necho Python was not found 1>&2\r\nexit /b " + fmt.Sprint(code) + "\r\n"
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := filepath.Join(dir, name)
	content := "#!/bin/sh\necho 'Python was not found' >&2\nexit " + fmt.Sprint(code) + "\n"
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeForwarder writes an executable named name that delegates to the real
// interpreter found before PATH was isolated, so the fallback assertion does
// not depend on the host exposing "python"/"py" as well as "python3".
func writeForwarder(t *testing.T, dir, name, program string, prefix []string) string {
	t.Helper()
	quoted := `"` + program + `"`
	if runtime.GOOS == "windows" {
		path := filepath.Join(dir, name+".bat")
		content := "@echo off\r\n" + quoted + " " + strings.Join(prefix, " ") + " %*\r\n"
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := filepath.Join(dir, name)
	args := ""
	for _, arg := range prefix {
		args += `"` + arg + `" `
	}
	content := "#!/bin/sh\nexec " + quoted + " " + args + `"$@"` + "\n"
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPythonCommandSkipsStoreAliasStub(t *testing.T) {
	realProgram, realPrefix, err := New(Config{}).pythonCommand()
	if err != nil {
		t.Skipf("跳过：本机没有可用的 Python 解释器（%v）", err)
	}
	dir := t.TempDir() // removed automatically when the test ends
	stub := writeExitStub(t, dir, "python3", 9009)
	realCandidate := writeForwarder(t, dir, "python", realProgram, realPrefix)
	t.Setenv("PATH", dir) // Only the 9009 stub and the forwarding interpreter are visible.

	// Sanity-check the fixture itself: it must be findable and must fail with
	// 9009 when executed, otherwise the test would prove nothing.
	if found, err := exec.LookPath("python3"); err != nil || !samePath(found, stub) {
		t.Fatalf("fixture not discoverable via LookPath: found=%q err=%v", found, err)
	}
	probe := exec.Command(stub, "--version")
	runErr := probe.Run()
	exitErr, ok := runErr.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 9009 {
		t.Fatalf("fixture did not exit 9009: %v", runErr)
	}

	program, _, err := New(Config{}).pythonCommand()
	if err != nil {
		t.Fatalf("pythonCommand rejected every candidate: %v", err)
	}
	if samePath(program, stub) {
		t.Fatalf("pythonCommand selected the 9009 stub %q", program)
	}
	if !samePath(program, realCandidate) {
		t.Fatalf("pythonCommand returned %q, want fallback to real Python via %q", program, realCandidate)
	}
}

func TestPythonCommandErrorMentionsExecutionAlias(t *testing.T) {
	dir := t.TempDir()
	stub := writeExitStub(t, dir, "python3", 9009)
	// Keep the stub findable while hiding python/py so every candidate fails.
	t.Setenv("PATH", dir)

	_, _, err := New(Config{}).pythonCommand()
	if err == nil {
		t.Fatalf("pythonCommand accepted the 9009 stub %q", stub)
	}
	message := err.Error()
	if !strings.Contains(message, "9009") {
		t.Fatalf("error does not surface the stub exit code: %v", err)
	}
	if !strings.Contains(message, "应用执行别名") {
		t.Fatalf("error does not hint at Windows app execution aliases: %v", err)
	}
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

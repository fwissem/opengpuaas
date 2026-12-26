// Package pagescript runs the scripts that docs/admin/backup-and-restore.md
// prints, as they are printed, with bash and a stand-in for oc. Only tests use it.
package pagescript

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// OC answers one call of oc: its arguments, its standard input when it reads
// one (-f -), and where its output goes. An error is a call that fails.
type OC func(args []string, in []byte, out io.Writer) error

// oc asks the test itself, by a local port: a new process of the test for each
// of the hundreds of calls takes minutes. The texts are in files, since bash
// variables hold no NUL and lose the last line ends.
const oc = `#!/bin/bash
r=stub-call.$$
printf '%s\0' "$@" > "$r.args"
if [[ " $* " == *" -f - "* ]]; then cat > "$r.in"; fi
exec 3<> "/dev/tcp/127.0.0.1/$OC_STUB_PORT" || exit 1
echo "$r" >&3
read -r code <&3 || exit 1
cat "$r.out"
exit "$code"
`

// Page is docs/admin/backup-and-restore.md, for a test of internal/<package>.
func Page(t *testing.T) string {
	t.Helper()
	page, err := os.ReadFile(filepath.Join("..", "..", "docs", "admin", "backup-and-restore.md"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(page), "\r\n", "\n")
}

// Script is the script name as the page prints it.
func Script(t *testing.T, name string) string {
	t.Helper()
	_, script, found := strings.Cut(Page(t), "cat > "+name+" <<'EOF'\n")
	script, _, ended := strings.Cut(script, "\n   EOF\n")
	if !found || !ended {
		t.Fatalf("the page does not print %s", name)
	}
	return strings.ReplaceAll("\n"+script+"\n", "\n   ", "\n")
}

// Run runs bash with args in dir, with answer as oc, and returns what it says.
func Run(t *testing.T, dir string, answer OC, args ...string) (out string, failed bool) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is needed to run the page's script: %v", err)
	}
	// A process started by a parallel test meanwhile would have the file open for
	// writing, and Linux does not run such a file ("Text file busy").
	syscall.ForkLock.RLock()
	err = os.WriteFile(filepath.Join(dir, "oc"), []byte(oc), 0o700) //nolint:gosec // an executable stub of the test
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- serve(l, dir, answer) }()
	_, port, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bash, args...) //nolint:gosec // the scripts of the page
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C", "OC_STUB_PORT="+port, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	b, err := cmd.CombinedOutput()
	if closeErr := l.Close(); closeErr != nil {
		t.Error(closeErr)
	}
	if serveErr := <-served; serveErr != nil {
		t.Errorf("the stand-in for oc: %v", serveErr)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n"), err != nil
}

// serve answers the calls one after the other until l is closed.
func serve(l net.Listener, dir string, answer OC) error {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := errors.Join(call(c, dir, answer), c.Close()); err != nil {
			return err
		}
	}
}

func call(c net.Conn, dir string, answer OC) error {
	var name string
	if _, err := fmt.Fscanln(c, &name); err != nil {
		return err
	}
	file := filepath.Join(dir, name)
	args, err := os.ReadFile(file + ".args") //nolint:gosec // written by the oc of Run in the folder of the test
	if err != nil {
		return err
	}
	in, err := os.ReadFile(file + ".in") //nolint:gosec // as above
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var out bytes.Buffer
	code := 0
	if err := answer(strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00"), in, &out); err != nil {
		fmt.Fprintln(&out, "error:", err)
		code = 1
	}
	if err := os.WriteFile(file+".out", out.Bytes(), 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintln(c, code)
	return err
}

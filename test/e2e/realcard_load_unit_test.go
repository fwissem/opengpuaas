//go:build !e2e

package e2e

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// loadRun is the script of the load on this machine, in a folder of its own.
type loadRun struct {
	dir  string
	cmd  *exec.Cmd
	out  bytes.Buffer
	stop context.CancelFunc
}

// shellEnv is all the environment of a script run here: the folders of the
// tools named, and what Windows needs to start a program.
func shellEnv(t *testing.T, tools ...string) []string {
	t.Helper()
	var dirs []string
	for _, tool := range tools {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s on this machine; CI runs this on Linux", tool)
		}
		if dir := filepath.Dir(path); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	env := []string{"PATH=" + strings.Join(dirs, string(os.PathListSeparator))}
	if runtime.GOOS == "windows" {
		env = append(env, "SYSTEMROOT="+os.Getenv("SYSTEMROOT"))
	}
	return env
}

// runLoad prepares the script. It starts in dir, with names of that folder only,
// and ends within a minute whatever happens: then its own files tell it to. A
// process that lives on after it keeps its output open and is an error of Wait.
func runLoad(t *testing.T, dir, script string) *loadRun {
	t.Helper()
	env := shellEnv(t, "sh", "sleep", "cat", "rm")
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	r := &loadRun{dir: dir, stop: cancel}
	r.cmd = exec.CommandContext(ctx, sh, "-c", script) //nolint:gosec // G204: the script under test
	r.cmd.Dir, r.cmd.Env, r.cmd.Stdout, r.cmd.Stderr = dir, env, &r.out, &r.out
	r.cmd.Cancel = func() error { return errors.Join(r.end(), r.remove("load")) }
	r.cmd.WaitDelay = 10 * time.Second
	t.Cleanup(cancel)
	return r
}

func (r *loadRun) path(name string) string { return filepath.Join(r.dir, name) }

func (r *loadRun) has(name string) bool {
	_, err := os.Stat(r.path(name))
	return err == nil
}

func (r *loadRun) write(name string) error { return os.WriteFile(r.path(name), nil, 0o600) }

func (r *loadRun) end() error { return r.write("load-end") }

func (r *loadRun) remove(name string) error {
	if err := os.Remove(r.path(name)); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// start starts the script, and has it ended and waited for when the test ends.
func (r *loadRun) start(t *testing.T) {
	t.Helper()
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if r.cmd.ProcessState == nil {
			r.stop()
			_ = r.cmd.Wait()
		}
	})
}

// finish ends the script by its own file and is an error when it did not end
// well, or something it started lives on.
func (r *loadRun) finish(t *testing.T) {
	t.Helper()
	if err := errors.Join(r.remove("load"), r.end()); err != nil {
		t.Fatal(err)
	}
	if err := r.cmd.Wait(); err != nil {
		t.Errorf("the script: %v: %s", err, r.out.String())
	}
}

func (r *loadRun) want(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !cond(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not seen within 20 s: %s", what)
		}
	}
}

func (r *loadRun) set(t *testing.T, name string) {
	t.Helper()
	if err := r.write(name); err != nil {
		t.Fatal(err)
	}
}

// on asks for the load and waits until every loop ran its program.
func (r *loadRun) on(t *testing.T) {
	t.Helper()
	r.set(t, "load")
	r.want(t, "the load on, every loop", func() bool { return r.has("load-on") && r.has("out-23") })
}

// off takes the request away and waits until the last loop has ended.
func (r *loadRun) off(t *testing.T) {
	t.Helper()
	if err := r.remove("load"); err != nil {
		t.Fatal(err)
	}
	r.want(t, "the load off", func() bool { return !r.has("load-on") })
}

// running are the loops whose stand-in says that it runs now.
func (r *loadRun) running(t *testing.T) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(r.dir, "run-*"))
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// loadFolder is a folder with a space in its name, and beside it files named as
// those of the script: it must never touch them.
func loadFolder(t *testing.T) string {
	t.Helper()
	outside := t.TempDir()
	dir := filepath.Join(outside, "a folder")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	beside := []string{"load", "load-on", "load-failed", "load-end", "out-0", "out-23"}
	for _, n := range beside {
		if err := os.WriteFile(filepath.Join(outside, n), []byte("beside"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		entries, err := os.ReadDir(outside)
		if err != nil || len(entries) != len(beside)+1 {
			t.Errorf("beside the folder: %v, %v; want it as it was", entries, err)
		}
		for _, n := range beside {
			if text, err := os.ReadFile(filepath.Join(outside, n)); err != nil || string(text) != "beside" { //nolint:gosec // G304: a file of this test
				t.Errorf("the file %s beside the folder: %q, %v; want it as it was", n, text, err)
			}
		}
	})
	return dir
}

// TestLoadScript runs the script of the load with a stand-in for the program: it
// starts when asked, is seen to stop, and starts again.
func TestLoadScript(t *testing.T) {
	t.Parallel()
	r := runLoad(t, loadFolder(t), loadScript(`{ : > "run-$i"; sleep 0.3; rm "run-$i"; }`))
	r.start(t)
	for range 2 {
		r.on(t)
		r.off(t)
		if left := r.running(t); len(left) > 0 {
			t.Errorf("the load is off and these run: %v", left)
		}
		if err := r.remove("out-23"); err != nil {
			t.Fatal(err)
		}
	}
	if r.has("load-failed") {
		t.Error("a load that worked is called failed")
	}
	r.finish(t)
}

// TestLoadScriptLateFailure: one loop that fails, late and beside others that
// work, or only while the load stops, is not forgotten: the load ends, and no
// second request hides it.
func TestLoadScriptLateFailure(t *testing.T) {
	t.Parallel()
	failed := func(t *testing.T, r *loadRun, words string) {
		t.Helper()
		r.want(t, "the load ended by the failure", func() bool { return r.has("load-failed") && !r.has("load-on") })
		r.set(t, "load")
		time.Sleep(2500 * time.Millisecond) // two looks of the script
		if r.has("load-on") {
			t.Error("the load started again after a failure")
		}
		text, err := os.ReadFile(r.path("load-failed"))
		if err != nil || !strings.Contains(string(text), words) {
			t.Errorf("load-failed holds %q, %v; want %q", text, err, words)
		}
		r.finish(t)
	}
	t.Run("one of many", func(t *testing.T) {
		t.Parallel()
		r := runLoad(t, loadFolder(t), loadScript(`{ sleep 0.3; [ "$i" != 7 ] || [ ! -e bad ] || { echo no device; false; }; }`))
		r.start(t)
		r.on(t)
		if r.has("load-failed") {
			t.Fatal("failed before it was told to")
		}
		r.set(t, "bad")
		failed(t, r, "loop 7 failed:\nno device")
	})
	t.Run("while it stops", func(t *testing.T) {
		t.Parallel()
		r := runLoad(t, loadFolder(t), loadScript(`{ sleep 0.5; [ -e load ] || { echo too late; false; }; }`))
		r.start(t)
		r.on(t)
		r.off(t)
		failed(t, r, "too late")
	})
}

// TestLoadScriptInterrupted: a run that is broken off ends the script and every
// loop of it.
func TestLoadScriptInterrupted(t *testing.T) {
	t.Parallel()
	r := runLoad(t, loadFolder(t), loadScript(`{ : > "run-$i"; sleep 0.3; rm "run-$i"; }`))
	r.start(t)
	r.on(t)
	r.stop()
	if err := r.cmd.Wait(); !errors.Is(err, context.Canceled) || errors.Is(err, exec.ErrWaitDelay) {
		t.Errorf("the interrupted script: %v, want it ended by the interruption, and nothing left of it", err)
	}
	if left := r.running(t); len(left) > 0 || r.has("load-on") {
		t.Errorf("after the interruption these run: %v, load-on %v", left, r.has("load-on"))
	}

	// What the check above rests on: a process that lives on is an error.
	left := runLoad(t, loadFolder(t), "( while [ ! -e load-end ]; do sleep 0.1; done; : > gone ) & exit 0")
	left.cmd.WaitDelay = 500 * time.Millisecond
	left.start(t)
	if err := left.cmd.Wait(); !errors.Is(err, exec.ErrWaitDelay) {
		t.Errorf("a script that leaves a process behind: %v, want %v", err, exec.ErrWaitDelay)
	}
	if err := left.end(); err != nil {
		t.Fatal(err)
	}
	left.want(t, "the process left behind has ended", func() bool { return left.has("gone") })
}

// TestLoadScriptNoFolder: without its folder nothing runs, here or in the pod.
func TestLoadScriptNoFolder(t *testing.T) {
	t.Parallel()
	dir := loadFolder(t)
	r := runLoad(t, filepath.Join(dir, "missing"), loadScript(": > ran"))
	if err := r.cmd.Start(); err == nil {
		r.stop()
		_ = r.cmd.Wait()
		t.Error("the script started without its folder")
	}
	pod := runLoad(t, dir, loadPodScript("missing", ": > ran"))
	for _, n := range []string{"load", "load-end"} { // the script would run the load once and end
		pod.set(t, n)
	}
	pod.start(t)
	if err := pod.cmd.Wait(); err == nil || pod.cmd.ProcessState.ExitCode() != 1 {
		t.Errorf("the pod's program without its folder: %v, want exit 1: %s", err, pod.out.String())
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Errorf("the folder holds %v, %v; want the two files of this test", entries, err)
	}
}

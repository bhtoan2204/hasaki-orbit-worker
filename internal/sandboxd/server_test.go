package sandboxd

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"hasaki-orbit-worker/internal/supervise"
)

// The test binary doubles as the process launcher, the way platform-sandboxd does.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "supervise" {
		supervise.Exit(supervise.Main(os.Args[2:]))
	}
	os.Exit(m.Run())
}

type client struct {
	t    *testing.T
	conn net.Conn
}

type outcome struct {
	stdout, stderr string
	pid            int
	result         *Result
	failure        string
}

func serve(t *testing.T, s *Server) string {
	t.Helper()
	// Unix socket paths are short: not under the (long) test temp directory.
	dir, err := os.MkdirTemp("/tmp", "sbxt-")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close(); os.RemoveAll(dir) })
	if s.Launcher == nil {
		s.Launcher = []string{os.Args[0], "supervise"}
	}
	go s.Serve(l)
	return socket
}

func open(t *testing.T, socket string, req Request) *client {
	t.Helper()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b, _ := json.Marshal(req)
	if err := writeFrame(conn, FrameRequest, b); err != nil {
		t.Fatal(err)
	}
	return &client{t, conn}
}

func (c *client) send(kind byte, payload string) {
	c.t.Helper()
	if err := writeFrame(c.conn, kind, []byte(payload)); err != nil {
		c.t.Fatal(err)
	}
}

// until reads frames until the result (or failure), or until stop returns true.
func (c *client) until(o *outcome, stop func() bool) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	for o.result == nil && o.failure == "" && (stop == nil || !stop()) {
		kind, payload, err := readFrame(c.conn, MaxRequestBytes)
		if err != nil {
			c.t.Fatalf("connection ended without a result: %v (stdout %q stderr %q)", err, o.stdout, o.stderr)
		}
		switch kind {
		case FrameStarted:
			var started struct{ Pid int }
			_ = json.Unmarshal(payload, &started)
			o.pid = started.Pid
		case FrameStdout:
			o.stdout += string(payload)
		case FrameStderr:
			o.stderr += string(payload)
		case FrameResult:
			o.result = &Result{}
			if err := json.Unmarshal(payload, o.result); err != nil {
				c.t.Fatal(err)
			}
		case FrameFailure:
			var f struct{ Error string }
			_ = json.Unmarshal(payload, &f)
			o.failure = f.Error
		}
	}
}

func run(t *testing.T, socket string, req Request) outcome {
	t.Helper()
	var o outcome
	open(t, socket, req).until(&o, nil)
	return o
}

func sh(script string) []string { return []string{"/bin/sh", "-c", script} }

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func gone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !alive(pid) {
			return
		}
		// A zombie still answers signal 0 until its parent reaps it.
		if stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			if i := strings.LastIndexByte(string(stat), ')'); i > 0 && strings.HasPrefix(string(stat[i+1:]), " Z") {
				return
			}
		}
	}
	t.Fatalf("process %d is still running", pid)
}

func TestExecStreamsOutputExitCodeAndOnlyTheRequestedEnvironment(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://secret")
	socket := serve(t, &Server{})
	o := run(t, socket, Request{
		Argv: sh(`echo out; echo err >&2; echo "db=[$DATABASE_URL] given=[$GIVEN]"; pwd; exit 7`),
		Cwd:  "/tmp",
		Env:  map[string]string{"GIVEN": "yes"},
	})
	if o.failure != "" || o.result.ExitCode == nil || *o.result.ExitCode != 7 {
		t.Fatalf("result %+v failure %q", o.result, o.failure)
	}
	if o.stdout != "out\ndb=[] given=[yes]\n/tmp\n" || o.stderr != "err\n" {
		t.Fatalf("stdout %q stderr %q", o.stdout, o.stderr)
	}
	if o.pid <= 0 {
		t.Fatal("no started frame")
	}
}

func TestStdinIsForwardedUntilItsEnd(t *testing.T) {
	socket := serve(t, &Server{})
	c := open(t, socket, Request{Argv: []string{"cat"}, Cwd: "/tmp", Stdin: true})
	c.send(FrameStdin, "hello ")
	c.send(FrameStdin, "world")
	c.send(FrameStdinEnd, "")
	var o outcome
	c.until(&o, nil)
	if o.stdout != "hello world" || *o.result.ExitCode != 0 {
		t.Fatalf("stdout %q result %+v", o.stdout, o.result)
	}
}

func TestSignalStopsTheCommandAndReportsIt(t *testing.T) {
	socket := serve(t, &Server{})
	c := open(t, socket, Request{Argv: sh("echo ready; sleep 60"), Cwd: "/tmp"})
	var o outcome
	c.until(&o, func() bool { return o.stdout != "" })
	c.send(FrameSignal, "SIGTERM")
	c.until(&o, nil)
	if o.result.Signal != "SIGTERM" || o.result.ExitCode != nil {
		t.Fatalf("result %+v", o.result)
	}
}

func TestAProcessLeftBehindDoesNotHoldTheResult(t *testing.T) {
	socket := serve(t, &Server{})
	// The command exits at once; its background child keeps the output open for a minute.
	o := run(t, socket, Request{Argv: sh(`sleep 60 & echo "bg $!"; exit 4`), Cwd: "/tmp"})
	if o.failure != "" || o.result.ExitCode == nil || *o.result.ExitCode != 4 {
		t.Fatalf("result %+v failure %q", o.result, o.failure)
	}
	left, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(o.stdout, "bg ")))
	if left <= 0 {
		t.Fatalf("stdout %q", o.stdout)
	}
	gone(t, left)
}

func TestAClosedConnectionStopsTheCommandAndWhatItStarted(t *testing.T) {
	socket := serve(t, &Server{KillAfter: 500 * time.Millisecond})
	// The child ignores SIGTERM: only the forced kill of the group ends it.
	c := open(t, socket, Request{Argv: sh(`sh -c 'trap "" TERM; echo child $$; sleep 60' & wait`), Cwd: "/tmp"})
	var o outcome
	c.until(&o, func() bool { return strings.Contains(o.stdout, "child ") })
	child, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(o.stdout, "child ")))
	if child <= 0 || !alive(child) {
		t.Fatalf("child not started: %q", o.stdout)
	}
	c.conn.Close()
	gone(t, o.pid)
	gone(t, child)
}

func TestEphemeralFilesAreVisibleToTheCommandCollectedAndRemoved(t *testing.T) {
	socket := serve(t, &Server{})
	o := run(t, socket, Request{
		Argv:    sh(`stat -c %a "$KEY"; cat "$KEY"; echo "$SANDBOX_FILES_DIR"; echo done > "` + FilesToken + `/out.txt"`),
		Cwd:     "/tmp",
		Env:     map[string]string{"KEY": FilesToken + "/id_key"},
		Files:   []File{{Name: "id_key", Content: "secret\n"}},
		Collect: []string{"out.txt", "missing.txt", "../etc/passwd"},
	})
	lines := strings.Split(strings.TrimSpace(o.stdout), "\n")
	if o.failure != "" || len(lines) != 3 || lines[0] != "600" || lines[1] != "secret" {
		t.Fatalf("stdout %q failure %q", o.stdout, o.failure)
	}
	if _, err := os.Stat(lines[2]); !os.IsNotExist(err) {
		t.Fatalf("the private directory %s outlived the command", lines[2])
	}
	if len(o.result.Files) != 1 || o.result.Files["out.txt"] != "done\n" {
		t.Fatalf("collected %v", o.result.Files)
	}
	bad := run(t, socket, Request{Argv: sh("true"), Cwd: "/tmp", Files: []File{{Name: "../escape", Content: "x"}}})
	if !strings.Contains(bad.failure, "plain name") {
		t.Fatalf("failure %q", bad.failure)
	}
}

func TestCommandsStartOnlyBelowTheRoots(t *testing.T) {
	root := t.TempDir()
	real, _ := filepath.EvalSymlinks(root)
	inside := filepath.Join(real, "repo")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	// A symlink below the root that leads out of it is resolved before the check.
	if err := os.Symlink("/etc", filepath.Join(real, "escape")); err != nil {
		t.Fatal(err)
	}
	socket := serve(t, &Server{Roots: []string{real}})
	if o := run(t, socket, Request{Argv: sh("pwd"), Cwd: inside}); strings.TrimSpace(o.stdout) != inside {
		t.Fatalf("stdout %q failure %q", o.stdout, o.failure)
	}
	for _, cwd := range []string{"/etc", filepath.Join(real, "escape"), real + "-sibling", filepath.Join(real, "missing")} {
		if o := run(t, socket, Request{Argv: sh("pwd"), Cwd: cwd}); o.failure == "" {
			t.Fatalf("cwd %s was accepted: %q", cwd, o.stdout)
		}
	}
	if o := run(t, socket, Request{Cwd: inside}); !strings.Contains(o.failure, "argv") {
		t.Fatalf("failure %q", o.failure)
	}
}

func TestSupervisedCommandsRunUnderTheLauncherAndReturnItsReport(t *testing.T) {
	socket := serve(t, &Server{})
	flags := []string{"--cgroup=none", "--grace=1s", "--class=verification", "--report=" + FilesToken + "/report.json"}
	o := run(t, socket, Request{Argv: sh("echo supervised; exit 3"), Cwd: "/tmp", Supervise: flags, Collect: []string{"report.json"}})
	if o.failure != "" || o.stdout != "supervised\n" || o.result.ExitCode == nil || *o.result.ExitCode != 3 {
		t.Fatalf("stdout %q result %+v failure %q stderr %q", o.stdout, o.result, o.failure, o.stderr)
	}
	var report struct {
		Engine   string `json:"engine"`
		Outcome  string `json:"outcome"`
		ExitCode *int   `json:"exit_code"`
	}
	if err := json.Unmarshal([]byte(o.result.Files["report.json"]), &report); err != nil {
		t.Fatalf("report %q: %v", o.result.Files["report.json"], err)
	}
	if report.Engine != "go" || report.ExitCode == nil || *report.ExitCode != 3 {
		t.Fatalf("report %+v", report)
	}

	// A stop is the launcher's graceful termination: the command and its descendants go, and the report says so.
	c := open(t, socket, Request{Argv: sh(`sh -c 'echo child $$; sleep 60' & wait`), Cwd: "/tmp", Supervise: flags, Collect: []string{"report.json"}})
	var stopped outcome
	c.until(&stopped, func() bool { return strings.Contains(stopped.stdout, "child ") })
	child, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(stopped.stdout, "child ")))
	c.send(FrameSignal, "SIGTERM")
	c.until(&stopped, nil)
	gone(t, child)
	if !strings.Contains(stopped.result.Files["report.json"], `"outcome":"canceled"`) {
		t.Fatalf("report %q", stopped.result.Files["report.json"])
	}
}

func TestCapabilitiesAndInside(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	socket := serve(t, &Server{Roots: []string{root}})
	caps := run(t, socket, Request{Op: "capabilities"})
	if caps.result == nil || caps.result.Capabilities == nil || caps.result.Capabilities.Pid != os.Getpid() ||
		len(caps.result.Capabilities.Roots) != 1 {
		t.Fatalf("capabilities %+v", caps.result)
	}
	c := open(t, socket, Request{Argv: sh("echo up; sleep 60"), Cwd: root})
	var o outcome
	c.until(&o, func() bool { return o.stdout != "" })
	found := run(t, socket, Request{Op: "inside", Roots: []string{root}})
	if len(found.result.Pids) == 0 {
		t.Fatalf("no process found inside %s", root)
	}
	if elsewhere := run(t, socket, Request{Op: "inside", Roots: []string{root + "-other"}}); len(elsewhere.result.Pids) != 0 {
		t.Fatalf("found %v outside", elsewhere.result.Pids)
	}
	if unknown := run(t, socket, Request{Op: "nope"}); !strings.Contains(unknown.failure, "unknown op") {
		t.Fatalf("failure %q", unknown.failure)
	}
}

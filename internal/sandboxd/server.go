package sandboxd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Server answers requests on one Unix socket.
type Server struct {
	// Roots are the only directories a command may start in (real paths). Empty: any directory.
	Roots []string
	// Launcher is the command that runs a supervised process: `Launcher... <flags> -- argv`.
	Launcher []string
	// KillAfter is how long a command gets after SIGTERM once its client is gone.
	KillAfter time.Duration
	Log       *slog.Logger

	bwrapOnce sync.Once
	bwrap     string
}

// Serve accepts connections until the listener is closed.
func (s *Server) Serve(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.handle(conn)
	}
}

type conn struct {
	net.Conn
	mu sync.Mutex
}

func (c *conn) send(kind byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return writeFrame(c.Conn, kind, payload)
}

func (c *conn) sendJSON(kind byte, v any) {
	b, _ := json.Marshal(v)
	_ = c.send(kind, b)
}

func (c *conn) fail(err error) {
	c.sendJSON(FrameFailure, map[string]string{"error": err.Error()})
}

func (s *Server) handle(raw net.Conn) {
	c := &conn{Conn: raw}
	defer c.Close()
	kind, payload, err := readFrame(c, MaxRequestBytes)
	if err != nil {
		return
	}
	var req Request
	if kind != FrameRequest || json.Unmarshal(payload, &req) != nil {
		c.fail(errors.New("the first frame must be a JSON request"))
		return
	}
	switch req.Op {
	case "", "exec":
		s.exec(c, req)
	case "capabilities":
		c.sendJSON(FrameResult, Result{Capabilities: &Capabilities{Bwrap: s.Bwrap(), Roots: s.Roots, Pid: os.Getpid()}})
	case "inside":
		c.sendJSON(FrameResult, Result{Pids: processesInside(req.Roots)})
	default:
		c.fail(fmt.Errorf("unknown op %q", req.Op))
	}
}

// allowed reports whether dir (as given by the client) resolves below one of the roots.
func (s *Server) allowed(dir string) (string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("cwd: %w", err)
	}
	if len(s.Roots) == 0 {
		return real, nil
	}
	for _, root := range s.Roots {
		if real == root || strings.HasPrefix(real, root+string(os.PathSeparator)) {
			return real, nil
		}
	}
	return "", fmt.Errorf("cwd %s is outside the sandbox roots", dir)
}

// privateDir creates the request's own directory with its ephemeral files.
func privateDir(files []File) (string, error) {
	dir, err := os.MkdirTemp("", "sbx-")
	if err != nil {
		return "", err
	}
	for _, f := range files {
		if f.Name == "" || f.Name != filepath.Base(f.Name) || f.Name == "." || f.Name == ".." {
			os.RemoveAll(dir)
			return "", fmt.Errorf("file name %q must be a plain name", f.Name)
		}
		mode := os.FileMode(0o600)
		if f.Mode != 0 {
			mode = os.FileMode(f.Mode) & 0o700
		}
		if err := os.WriteFile(filepath.Join(dir, f.Name), []byte(f.Content), mode); err != nil {
			os.RemoveAll(dir)
			return "", err
		}
	}
	return dir, nil
}

func (s *Server) exec(c *conn, req Request) {
	if len(req.Argv) == 0 {
		c.fail(errors.New("argv is required"))
		return
	}
	cwd, err := s.allowed(req.Cwd)
	if err != nil {
		c.fail(err)
		return
	}
	dir, err := privateDir(req.Files)
	if err != nil {
		c.fail(err)
		return
	}
	defer os.RemoveAll(dir)
	place := func(v string) string { return strings.ReplaceAll(v, FilesToken, dir) }

	argv := make([]string, 0, len(s.Launcher)+len(req.Supervise)+len(req.Argv)+1)
	supervised := len(req.Supervise) > 0
	if supervised {
		if len(s.Launcher) == 0 {
			c.fail(errors.New("this daemon has no process launcher"))
			return
		}
		argv = append(argv, s.Launcher...)
		for _, flag := range req.Supervise {
			argv = append(argv, place(flag))
		}
		argv = append(argv, "--")
	}
	for _, a := range req.Argv {
		argv = append(argv, place(a))
	}
	env := make([]string, 0, len(req.Env)+2)
	hasPath := false
	for k, v := range req.Env {
		if strings.ContainsAny(k, "=\x00") || k == "" {
			continue
		}
		hasPath = hasPath || k == "PATH"
		env = append(env, k+"="+place(v))
	}
	if !hasPath {
		env = append(env, "PATH="+os.Getenv("PATH"))
	}
	env = append(env, "SANDBOX_FILES_DIR="+dir)

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = env
	// Its own process group: a forced stop reaches the command and whatever it started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdin io.WriteCloser
	if req.Stdin {
		if stdin, err = cmd.StdinPipe(); err != nil {
			c.fail(err)
			return
		}
	}
	// Plain pipes, read here: the command's exit is then independent of who else still holds its output.
	outR, outW, err1 := os.Pipe()
	errR, errW, err2 := os.Pipe()
	if err1 != nil || err2 != nil {
		c.fail(errors.Join(err1, err2))
		return
	}
	defer outR.Close()
	defer errR.Close()
	cmd.Stdout, cmd.Stderr = outW, errW
	err = cmd.Start()
	outW.Close()
	errW.Close()
	if err != nil {
		c.fail(err)
		return
	}
	pid := cmd.Process.Pid
	c.sendJSON(FrameStarted, map[string]int{"pid": pid})

	streams := make(chan struct{}, 2)
	pump := func(kind byte, r io.Reader) {
		defer func() { streams <- struct{}{} }()
		buf := make([]byte, 64<<10)
		for {
			n, err := r.Read(buf)
			if n > 0 && c.send(kind, buf[:n]) != nil {
				// The client is gone: keep draining so the command is not blocked on a full pipe while it is stopped.
				_, _ = io.Copy(io.Discard, r)
				return
			}
			if err != nil {
				return
			}
		}
	}
	go pump(FrameStdout, outR)
	go pump(FrameStderr, errR)

	exited := make(chan struct{})
	go s.control(c, pid, supervised, stdin, exited)

	waitErr := cmd.Wait()
	close(exited)
	// The command is over: whatever it left in its group goes with it. A signal sent to the group can miss a process
	// that was being forked at that instant; it would otherwise keep the output open and this request waiting.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	// Output is complete once every writer is gone. One that left the group (setsid) is not waited for.
	drained := time.After(3 * time.Second)
	for open := 2; open > 0; {
		select {
		case <-streams:
			open--
		case <-drained:
			outR.Close()
			errR.Close()
			open = 0
		}
	}

	result := Result{}
	if state := cmd.ProcessState; state != nil {
		if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			result.Signal = unix.SignalName(ws.Signal())
		} else {
			code := state.ExitCode()
			result.ExitCode = &code
		}
	} else if waitErr != nil {
		c.fail(waitErr)
		return
	}
	for _, name := range req.Collect {
		if name != filepath.Base(name) {
			continue
		}
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil && len(b) <= MaxDataBytes {
			if result.Files == nil {
				result.Files = map[string]string{}
			}
			result.Files[name] = string(b)
		}
	}
	// Gone before the client learns the command ended: a credential never outlives its command, even briefly.
	os.RemoveAll(dir)
	c.sendJSON(FrameResult, result)
}

// control applies what the client sends while the command runs, and stops the command when the client disappears.
func (s *Server) control(c *conn, pid int, supervised bool, stdin io.WriteCloser, exited <-chan struct{}) {
	// The launcher forwards a signal to its command and cleans up the tree itself; a bare command gets it as a group.
	target := -pid
	if supervised {
		target = pid
	}
	for {
		kind, payload, err := readFrame(c, MaxDataBytes)
		if err != nil {
			break
		}
		switch kind {
		case FrameStdin:
			if stdin != nil {
				_, _ = stdin.Write(payload)
			}
		case FrameStdinEnd:
			if stdin != nil {
				_ = stdin.Close()
			}
		case FrameSignal:
			if sig := unix.SignalNum(string(payload)); sig != 0 {
				_ = syscall.Kill(target, sig)
			}
		}
	}
	if stdin != nil {
		_ = stdin.Close()
	}
	select {
	case <-exited:
		return
	default:
	}
	// The client went away mid-run (core stopped or canceled): the command must not outlive it.
	_ = syscall.Kill(target, syscall.SIGTERM)
	after := s.KillAfter
	if after <= 0 {
		after = 10 * time.Second
	}
	select {
	case <-exited:
	case <-time.After(after):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// Bwrap is the bubblewrap binary when a sandbox can actually be created here. Probed once: container runtimes that
// block unprivileged user namespaces make bwrap fail at start, which only an attempt shows.
func (s *Server) Bwrap() string {
	s.bwrapOnce.Do(func() {
		path, err := exec.LookPath("bwrap")
		if err != nil {
			return
		}
		probe := exec.Command(path, "--unshare-user", "--unshare-pid", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "true")
		if out, err := probe.CombinedOutput(); err != nil {
			if s.Log != nil {
				s.Log.Warn("bubblewrap cannot create a sandbox in this container; commands run without a nested sandbox",
					"error", strings.TrimSpace(string(out)))
			}
			return
		}
		s.bwrap = path
	})
	return s.bwrap
}

// processesInside lists live processes whose working directory is one of roots or below it.
func processesInside(roots []string) []int {
	pids := []int{}
	entries, err := os.ReadDir("/proc")
	if err != nil || len(roots) == 0 {
		return pids
	}
	self := os.Getpid()
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		cwd, err := os.Readlink("/proc/" + e.Name() + "/cwd")
		if err != nil {
			continue
		}
		for _, root := range roots {
			if cwd == root || strings.HasPrefix(cwd, root+"/") {
				pids = append(pids, pid)
				break
			}
		}
	}
	return pids
}

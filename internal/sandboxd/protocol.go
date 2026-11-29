// Package sandboxd is the execution side of the platform when it runs in containers: the control plane (core) holds
// the database and auth secrets and executes nothing; this daemon, in its own container without those secrets, runs
// every command core asks for (agent CLIs, verification commands, git) and streams it back.
//
// Transport: a Unix socket on a volume the two containers share. Access is the socket file's permission; there is no
// token and no network listener. One connection is one request.
//
// Wire format, both directions: frames of [1 byte type][4 bytes big-endian length][payload].
//
//	client → server   'R' request (JSON, first frame)   'I' stdin bytes   'E' stdin end   'S' signal name
//	server → client   'P' started (JSON {pid})          'O' stdout bytes  'e' stderr bytes
//	                  'X' result (JSON, last frame)     'F' failure (JSON {error}, last frame)
//
// Closing the connection before the result stops the command and everything it started.
package sandboxd

import (
	"encoding/binary"
	"errors"
	"io"
)

const (
	FrameRequest  = 'R'
	FrameStdin    = 'I'
	FrameStdinEnd = 'E'
	FrameSignal   = 'S'
	FrameStarted  = 'P'
	FrameStdout   = 'O'
	FrameStderr   = 'e'
	FrameResult   = 'X'
	FrameFailure  = 'F'

	// MaxRequestBytes bounds the request frame (it carries the ephemeral files); MaxDataBytes every other frame.
	MaxRequestBytes = 16 << 20
	MaxDataBytes    = 1 << 20

	// FilesToken in argv, launcher flags and environment values is replaced by the private directory of this request.
	FilesToken = "@@SANDBOX_FILES@@"
)

// File is created (0600 unless Mode says otherwise) in the request's private directory before the command starts and
// removed with that directory when it ends: credentials for one run never rest on a shared volume.
type File struct {
	Name    string `json:"name"`
	Content string `json:"content"`
	Mode    uint32 `json:"mode,omitempty"`
}

// Request is the first frame of a connection.
type Request struct {
	// Op: "exec" (default), "capabilities" or "inside".
	Op string `json:"op,omitempty"`

	// exec
	Argv []string `json:"argv,omitempty"`
	Cwd  string   `json:"cwd,omitempty"`
	// Env is the command's whole environment: nothing of the daemon's own is inherited except PATH when absent.
	Env   map[string]string `json:"env,omitempty"`
	Stdin bool              `json:"stdin,omitempty"`
	// Supervise, when set, runs the command under the process launcher (internal/supervise) with these flags.
	Supervise []string `json:"supervise,omitempty"`
	Files     []File   `json:"files,omitempty"`
	// Collect names files of the private directory to return with the result (the launcher's report).
	Collect []string `json:"collect,omitempty"`

	// inside
	Roots []string `json:"roots,omitempty"`
}

// Result is the last frame of a successful request.
type Result struct {
	// exec
	ExitCode *int              `json:"exit_code"`
	Signal   string            `json:"signal,omitempty"`
	Files    map[string]string `json:"files,omitempty"`
	// capabilities
	Capabilities *Capabilities `json:"capabilities,omitempty"`
	// inside
	Pids []int `json:"pids,omitempty"`
}

// Capabilities is what this container can do; core asks instead of probing its own.
type Capabilities struct {
	// Bwrap is the bubblewrap path when unprivileged namespaces work here, "" when the container runtime blocks them
	// (then the container itself is the boundary and commands run without a nested sandbox).
	Bwrap string   `json:"bwrap"`
	Roots []string `json:"roots"`
	Pid   int      `json:"pid"`
}

func writeFrame(w io.Writer, kind byte, payload []byte) error {
	head := [5]byte{kind}
	binary.BigEndian.PutUint32(head[1:], uint32(len(payload)))
	if _, err := w.Write(head[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func readFrame(r io.Reader, max uint32) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > max {
		return 0, nil, errors.New("frame too large")
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return head[0], payload, nil
}

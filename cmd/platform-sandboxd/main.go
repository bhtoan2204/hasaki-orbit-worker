// Command platform-sandboxd is the execution daemon of a containerised installation: it runs in the sandbox container
// (no database credentials, no auth secret) and executes what the control plane asks over a Unix socket. See
// internal/sandboxd.
//
//	platform-sandboxd --socket /run/orbit/sandboxd.sock --root /data
//	platform-sandboxd supervise [launcher flags] -- command   (internal: the process launcher, internal/supervise)
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"hasaki-orbit-worker/internal/sandboxd"
	"hasaki-orbit-worker/internal/supervise"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "supervise" {
		supervise.Exit(supervise.Main(os.Args[2:]))
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	socket := flag.String("socket", os.Getenv("PLATFORM_SANDBOX_SOCKET"), "Unix socket to listen on (PLATFORM_SANDBOX_SOCKET)")
	roots := flag.String("root", os.Getenv("PLATFORM_SANDBOX_ROOTS"), "':'-separated directories commands may start in (PLATFORM_SANDBOX_ROOTS); empty = any")
	flag.Parse()
	if *socket == "" {
		fmt.Fprintln(os.Stderr, "platform-sandboxd: --socket (or PLATFORM_SANDBOX_SOCKET) is required")
		os.Exit(2)
	}
	self, err := os.Executable()
	if err != nil {
		log.Error("cannot locate this binary", "error", err.Error())
		os.Exit(1)
	}
	server := &sandboxd.Server{Launcher: []string{self, "supervise"}, Log: log}
	for _, root := range strings.Split(*roots, ":") {
		if root == "" {
			continue
		}
		real, err := filepath.EvalSymlinks(root)
		if err != nil {
			log.Error("sandbox root is not usable", "root", root, "error", err.Error())
			os.Exit(1)
		}
		server.Roots = append(server.Roots, real)
	}
	// A socket left by a previous run of this container is stale: nothing else may listen here.
	_ = os.Remove(*socket)
	old := syscall.Umask(0o117) // 0660: the control plane shares this user or group
	listener, err := net.Listen("unix", *socket)
	syscall.Umask(old)
	if err != nil {
		log.Error("cannot listen", "socket", *socket, "error", err.Error())
		os.Exit(1)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-stop
		_ = listener.Close()
	}()
	log.Info("platform-sandboxd listening", "socket", *socket, "roots", server.Roots, "bwrap", server.Bwrap() != "")
	if err := server.Serve(listener); err != nil {
		log.Error("serve", "error", err.Error())
		os.Exit(1)
	}
	_ = os.Remove(*socket)
}

// SPDX-FileCopyrightText: Copyright 2026 SAP SE or an SAP affiliate company
//
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"

	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"

	commonv1 "github.com/c5c3/cobaltcore/internal/common/types"
)

// runCheckJob runs the container of an adoption check Job the way its pod
// does, with the Job's command and environment, and returns the exit code
// and the combined output. A machine without python3 skips the test.
func runCheckJob(t *testing.T, j *batchv1.Job) (int, string) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	c := j.Spec.Template.Spec.Containers[0]
	//nolint:gosec // G204: the command and the environment are the Job's own, built by this package.
	cmd := exec.CommandContext(t.Context(), c.Command[0], c.Command[1:]...)
	cmd.Env = os.Environ()
	for _, e := range c.Env {
		cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
	}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), string(out)
	}
	if err != nil {
		t.Fatalf("running Job %s: %v", j.Name, err)
	}
	return 0, string(out)
}

// scriptServer listens on 127.0.0.1 and returns its host:port. It answers
// every request a connection sends with reply; a nil reply reads the request
// and never answers. A connection ends when the client closes it, and the
// listener when the test ends.
func scriptServer(t *testing.T, reply []byte) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				buf := make([]byte, 64)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
					if reply != nil {
						_, _ = conn.Write(reply)
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// refusingAddr returns the host:port of a TCP socket on 127.0.0.1 that is
// bound but never listens, so a connection to it is refused. The socket holds
// its port until the test ends, so no listener of a parallel test can take it.
func refusingAddr(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("creating a socket: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("binding a socket: %v", err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("reading the socket address: %v", err)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(sa.(*syscall.SockaddrInet4).Port))
}

// TestAttachCacheCheckScript runs the cache attach-check Job's program
// against local servers: it passes only when every server answers the
// memcached version command, and fails on another reply, a refused
// connection, a server that never answers within 5 seconds, or any one of
// several servers failing.
func TestAttachCacheCheckScript(t *testing.T) {
	version := []byte("VERSION 1.6.21\r\n")
	for _, tt := range []struct {
		name     string
		servers  func(t *testing.T) []string
		wantExit int
	}{
		{
			name: "every server answers VERSION",
			servers: func(t *testing.T) []string {
				return []string{scriptServer(t, version), scriptServer(t, version)}
			},
		},
		{
			name:     "an ERROR reply",
			servers:  func(t *testing.T) []string { return []string{scriptServer(t, []byte("ERROR\r\n"))} },
			wantExit: 1,
		},
		{
			name:     "a refused connection",
			servers:  func(t *testing.T) []string { return []string{refusingAddr(t)} },
			wantExit: 1,
		},
		{
			name:     "a server that never answers",
			servers:  func(t *testing.T) []string { return []string{scriptServer(t, nil)} },
			wantExit: 1,
		},
		{
			name: "the second of two servers refuses",
			servers: func(t *testing.T) []string {
				return []string{scriptServer(t, version), refusingAddr(t)}
			},
			wantExit: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			servers := tt.servers(t)
			cp.Spec.Infrastructure.Cache.Servers = servers

			code, out := runCheckJob(t, attachCacheCheckJob(cp, commonv1.ImageSpec{Repository: "keystone", Tag: "2026.1"}))
			g.Expect(code).To(Equal(tt.wantExit), "output:\n%s", out)
			if tt.wantExit == 0 {
				g.Expect(out).To(ContainSubstring(servers[0] + ": VERSION 1.6.21"))
				return
			}
			g.Expect(out).To(ContainSubstring(servers[len(servers)-1]+": "), "a failed check names the server that failed")
		})
	}
}

// TestStopCheckScript runs the stop-check Job's program against local
// backends: it passes only when no backend accepts a connection, counting a
// refused connection and a name that does not resolve as silent, and fails
// when any one of several backends accepts, naming it.
func TestStopCheckScript(t *testing.T) {
	for _, tt := range []struct {
		name     string
		backends func(t *testing.T) []string
		serving  int // index of the backend that accepts, -1 for none
		wantExit int
	}{
		{
			name:     "every backend refuses",
			backends: func(t *testing.T) []string { return []string{refusingAddr(t), refusingAddr(t)} },
			serving:  -1,
		},
		{
			name:     "a name that does not resolve",
			backends: func(*testing.T) []string { return []string{"keystone.invalid:5000"} },
			serving:  -1,
		},
		{
			name:     "the second of two backends accepts",
			backends: func(t *testing.T) []string { return []string{refusingAddr(t), scriptServer(t, nil)} },
			serving:  1,
			wantExit: 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := NewGomegaWithT(t)
			cp := adoptionExternalControlPlane()
			flipAdoptionToManaged(cp)
			backends := tt.backends(t)
			cp.Spec.Services.Keystone.Adoption.ExistingBackends = backends

			code, out := runCheckJob(t, stopCheckJob(cp, commonv1.ImageSpec{Repository: "keystone", Tag: "2026.1"}))
			g.Expect(code).To(Equal(tt.wantExit), "output:\n%s", out)
			for i, backend := range backends {
				if i == tt.serving {
					g.Expect(out).To(ContainSubstring(backend + ": accepts connections"))
					continue
				}
				g.Expect(out).To(ContainSubstring(backend + ": silent"))
			}
		})
	}
}

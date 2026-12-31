//go:build linux || darwin

// Package runner starts the wrapped command. The command inherits the terminal
// itself, not a copy of it, so colours, input and window size changes need no
// help. undocmd only has to stay out of the way.
package runner

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// Exit codes for commands that could not be started, as in a shell.
const (
	ExitNotExecutable = 126
	ExitNotFound      = 127
)

// Find looks the command up in PATH.
func Find(name string) (file string, code int, err error) {
	file, err = exec.LookPath(name)
	switch {
	case err == nil:
		return file, 0, nil
	case errors.Is(err, fs.ErrPermission), errors.Is(err, exec.ErrDot):
		return "", ExitNotExecutable, err
	}
	return "", ExitNotFound, err
}

// foreground reports whether undocmd's process group owns the terminal. If so,
// the terminal already delivers Ctrl+C and Ctrl+\ to the command as well.
func foreground() bool {
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return false
	}
	defer tty.Close()
	pgrp, err := unix.IoctlGetInt(int(tty.Fd()), unix.TIOCGPGRP)
	return err == nil && pgrp == unix.Getpgrp()
}

// Run starts file and waits for it. started is called with the PID right
// after the start. After Run returns, terminal signals stay blocked so the
// result can be stored in peace; call the returned release when done.
func Run(file string, args []string, started func(pid int)) (code int, release func(), err error) {
	sigs := make(chan os.Signal, 32)
	for _, s := range []os.Signal{unix.SIGINT, unix.SIGQUIT, unix.SIGTERM, unix.SIGHUP,
		unix.SIGUSR1, unix.SIGUSR2, unix.SIGTSTP} {
		// Keep ignored signals ignored (nohup), and let the command inherit that.
		if !signal.Ignored(s) {
			signal.Notify(sigs, s)
		}
	}
	release = func() { signal.Stop(sigs) }

	var saved *term.State
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		saved, _ = term.GetState(fd)
	}
	cmd := &exec.Cmd{Path: file, Args: args, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ExitNotFound, release, err
		}
		return ExitNotExecutable, release, err
	}
	pid := cmd.Process.Pid
	started(pid)

	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case s := <-sigs:
				switch s {
				case unix.SIGTSTP:
					// Ctrl+Z reached the command too. If it stops, wait below
					// notices and undocmd stops with it.
				case unix.SIGINT, unix.SIGQUIT:
					if !foreground() {
						unix.Kill(pid, s.(unix.Signal))
					}
				default:
					unix.Kill(pid, s.(unix.Signal))
				}
			}
		}
	}()

	for {
		var ws unix.WaitStatus
		_, err := unix.Wait4(pid, &ws, unix.WUNTRACED, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return ExitNotExecutable, release, err
		}
		switch {
		case ws.Stopped():
			suspend(pid)
		case ws.Signaled():
			if saved != nil {
				// A killed full-screen program cannot clean up after itself.
				term.Restore(int(os.Stdin.Fd()), saved)
			}
			return 128 + int(ws.Signal()), release, nil
		case ws.Exited():
			return ws.ExitStatus(), release, nil
		}
	}
}

// suspend stops undocmd together with its command, so the shell gets its
// prompt back, and wakes the command up again after "fg".
func suspend(pid int) {
	if !foreground() {
		return
	}
	cont := make(chan os.Signal, 1)
	signal.Notify(cont, unix.SIGCONT)
	defer signal.Stop(cont)
	unix.Kill(unix.Getpid(), unix.SIGSTOP)
	<-cont
	unix.Kill(pid, unix.SIGCONT)
}

//go:build unix

// SPDX-FileCopyrightText: 2026 The Samoyed Authors
// SPDX-License-Identifier: AGPL-3.0-or-later

package direwolf

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// sigpipeExitCode is what the test binary exits with once it has reported a
// SIGPIPE.
const sigpipeExitCode = 2

// highestReportedFD bounds the file descriptors a SIGPIPE report describes.
const highestReportedFD = 64

// TestMain turns a SIGPIPE that would have killed the test binary into a
// report, rather than a binary that is simply gone with "signal: broken pipe"
// and nothing else to go on.
//
// Go raises SIGPIPE when a write to file descriptor 1 or 2 finds a broken pipe
// or socket - going by the descriptor's number alone, so a pipe or socket that
// has somehow ended up on 1 or 2 counts - and a broken-pipe write from a C
// thread (PortAudio's, say) raises one wherever it went.  Unhandled, either
// kills the process on the spot.  Asked for here, either makes the write fail
// with EPIPE instead.
//
// Asking for SIGPIPE also delivers the ones Go otherwise ignores, from Go code
// writing to a broken pipe or socket on any other descriptor - which the tests
// do in passing, and which only fail that write.  So the report, and failing
// the run, are kept for when descriptor 1 or 2 no longer refers to what it did
// at startup; any other SIGPIPE gets a line saying so, which shows in the
// output of a run that fails for some other reason, and the tests carry on.
// (Only the SIGPIPEs Go raises itself, for descriptors 1 and 2, are sure to
// arrive: the kernel's are never delivered to a process that started with
// SIGPIPE blocked, as Go leaves an inherited signal mask alone for it.)
//
// The report goes to a copy of standard output taken before any test runs,
// which is still the original even if something has since taken descriptor
// 1 or 2 over.
func TestMain(m *testing.M) {
	var out = startupStdout()

	var stdoutAtStart = fdIdentity(unix.Stdout)
	var stderrAtStart = fdIdentity(unix.Stderr)

	var sigs = make(chan os.Signal, 1)
	signal.Notify(sigs, unix.SIGPIPE)

	go func() {
		for range sigs {
			if fdIdentity(unix.Stdout) == stdoutAtStart && fdIdentity(unix.Stderr) == stderrAtStart {
				fmt.Fprintln(out, "SIGPIPE, with stdout and stderr as they were at startup: a broken pipe elsewhere, or a write from C")

				continue
			}

			reportSIGPIPE(out, stdoutAtStart, stderrAtStart)

			os.Exit(sigpipeExitCode)
		}
	}()

	os.Exit(m.Run())
}

// startupStdout is a copy of standard output, kept apart from descriptor 1,
// falling back to os.Stdout if it can't be made.
func startupStdout() io.Writer {
	var fd, err = unix.Dup(unix.Stdout)
	if err != nil {
		return os.Stdout
	}

	unix.CloseOnExec(fd)

	return os.NewFile(uintptr(fd), "stdout at startup")
}

// reportSIGPIPE writes out what TestMain says it does.
func reportSIGPIPE(out io.Writer, stdoutAtStart, stderrAtStart string) {
	fmt.Fprintln(out, "SIGPIPE: a write found a broken pipe or socket on stdout or stderr, which no longer refers to what it did at startup; the test binary would have been killed")

	fmt.Fprintln(out, "Low file descriptors:")

	for fd := range highestReportedFD {
		var identity = fdIdentity(fd)
		if identity == "" {
			continue
		}

		var note string

		switch {
		case fd == unix.Stdout && identity != stdoutAtStart:
			note = " (not what stdout was at startup: " + stdoutAtStart + ")"
		case fd == unix.Stderr && identity != stderrAtStart:
			note = " (not what stderr was at startup: " + stderrAtStart + ")"
		}

		fmt.Fprintf(out, "  %d: %s%s\n", fd, identity, note)
	}

	var stacks = make([]byte, 1<<22)

	fmt.Fprintf(out, "Goroutines:\n%s\n", stacks[:runtime.Stack(stacks, true)])
}

// fdIdentity says what kind of file descriptor fd is and which one, or is ""
// if fd isn't open.
func fdIdentity(fd int) string {
	var stat unix.Stat_t

	var err = unix.Fstat(fd, &stat)
	if err != nil {
		return ""
	}

	var kind string

	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFIFO:
		kind = "pipe"
	case unix.S_IFSOCK:
		kind = "socket"
	case unix.S_IFCHR:
		kind = "character device"
	case unix.S_IFREG:
		kind = "file"
	case unix.S_IFDIR:
		kind = "directory"
	default:
		kind = "other"
	}

	return fmt.Sprintf("%s %v:%v", kind, stat.Dev, stat.Ino)
}

// sigpipeEnv makes a copy of the test binary run by TestSIGPIPE provoke a
// SIGPIPE: "stderr" on file descriptor 2, "elsewhere" on another.
const sigpipeEnv = "SAMOYED_TEST_PROVOKE_SIGPIPE"

// provokeSIGPIPE writes into a pipe nobody reads, from file descriptor 2 if
// onStderr and from the pipe's own descriptor otherwise.
func provokeSIGPIPE(t *testing.T, onStderr bool) {
	t.Helper()

	var reader, writer, err = os.Pipe()
	require.NoError(t, err)
	require.NoError(t, reader.Close())

	var target = writer
	if onStderr {
		require.NoError(t, dupOntoStderr(int(writer.Fd())))

		target = os.Stderr
	}

	var _, writeErr = target.WriteString("into a pipe nobody reads\n")
	require.ErrorIs(t, writeErr, unix.EPIPE, "the write should fail rather than kill the process")

	// Give TestMain the chance to act on the signal: for stderr, by ending the
	// process before this returns.
	time.Sleep(2 * time.Second)
}

// runProvokingSIGPIPE runs a copy of the test binary that provokes a SIGPIPE
// where says, and returns what it printed and its exit code.
func runProvokingSIGPIPE(t *testing.T, where string) (string, int) {
	t.Helper()

	var cmd = exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSIGPIPE$", "-test.v") //nolint:gosec // G204: our own test binary.
	cmd.Env = append(os.Environ(), sigpipeEnv+"="+where)

	var out, err = cmd.Output()
	if err == nil {
		return string(out), 0
	}

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "%s", out)

	return string(out), exitErr.ExitCode()
}

// A broken pipe on stderr is reported, and fails the run, rather than killing
// the test binary outright; one elsewhere is noted and the tests carry on.
// That can only be seen from outside, so the test runs copies of itself.
func TestSIGPIPE(t *testing.T) {
	t.Parallel()

	switch os.Getenv(sigpipeEnv) {
	case "stderr":
		provokeSIGPIPE(t, true)

		return
	case "elsewhere":
		provokeSIGPIPE(t, false)

		return
	}

	t.Run("on stderr", func(t *testing.T) {
		t.Parallel()

		var output, code = runProvokingSIGPIPE(t, "stderr")

		assert.Equal(t, sigpipeExitCode, code, "rather than being killed by the signal: %s", output)
		assert.Contains(t, output, "SIGPIPE: a write found a broken pipe")
		assert.Regexp(t, `\n  2: pipe .* \(not what stderr was at startup`, output)
		assert.Contains(t, output, "provokeSIGPIPE")
	})

	t.Run("elsewhere", func(t *testing.T) {
		t.Parallel()

		var output, code = runProvokingSIGPIPE(t, "elsewhere")

		// Whether a note shows depends on the kernel's SIGPIPE reaching the
		// copy at all, which it didn't on the arm64 CI runner - see TestMain.
		// What matters is that the run carries on.
		assert.Equal(t, 0, code, "a broken pipe elsewhere should not fail the run: %s", output)
		assert.NotContains(t, output, "SIGPIPE: a write found a broken pipe")
	})
}

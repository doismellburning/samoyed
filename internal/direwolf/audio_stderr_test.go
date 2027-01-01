//go:build unix

// SPDX-FileCopyrightText: 2026 The Samoyed Authors
// SPDX-License-Identifier: AGPL-3.0-or-later

package direwolf

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// alsaNoise is the sort of thing libasound writes straight to file descriptor
// 2, from underneath PortAudio, on a machine whose ALSA configuration mentions
// a card that isn't there.
const alsaNoise = "ALSA lib confmisc.c:855:(parse_card) cannot find card '0'\n" +
	"ALSA lib pcm.c:2722:(snd_pcm_open_noupdate) Unknown PCM sysdefault\n"

// stderrIdentity identifies whatever file descriptor 2 currently refers to, so
// a test can check it was put back.  A string because the types of the fields
// vary between platforms.
func stderrIdentity(t *testing.T) string {
	t.Helper()

	var stat unix.Stat_t

	require.NoError(t, unix.Fstat(unix.Stderr, &stat))

	return fmt.Sprintf("%v:%v", stat.Dev, stat.Ino)
}

// captureStdout collects what fn prints to stdout and what it logs through
// logrus, as samoyed-direwolf sends both to stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	var oldStdout = os.Stdout
	var oldLogOutput = logrus.StandardLogger().Out

	defer func() {
		os.Stdout = oldStdout
		logrus.SetOutput(oldLogOutput)
	}()

	var reader, writer, err = os.Pipe()

	require.NoError(t, err)

	os.Stdout = writer
	logrus.SetOutput(writer)

	fn()

	os.Stdout = oldStdout
	logrus.SetOutput(oldLogOutput)

	require.NoError(t, writer.Close())

	var out, readErr = io.ReadAll(reader)

	require.NoError(t, readErr)
	require.NoError(t, reader.Close())

	return string(out)
}

//nolint:paralleltest // Serial: redirects file descriptor 2, which is process-wide.
func TestCaptureStderrFDCapturesNativeWrites(t *testing.T) {
	var before = stderrIdentity(t)

	var captured = captureStderrFD(func() {
		var _, err = unix.Write(unix.Stderr, []byte(alsaNoise))
		require.NoError(t, err)
	})

	assert.Equal(t, alsaNoise, captured)
	assert.Equal(t, before, stderrIdentity(t), "stderr should have been restored")
}

//nolint:paralleltest // Serial: redirects file descriptor 2, which is process-wide.
func TestCaptureStderrFDDrainsMoreThanItKeeps(t *testing.T) {
	// More than a pipe will buffer, so this deadlocks if the reader stops
	// reading once it has all it intends to keep.
	var flood = strings.Repeat(alsaNoise, (maxCapturedStderr/len(alsaNoise))+1000)

	var captured = captureStderrFD(func() {
		var _, err = unix.Write(unix.Stderr, []byte(flood))
		require.NoError(t, err)
	})

	assert.LessOrEqual(t, len(captured), maxCapturedStderr)
	assert.True(t, strings.HasPrefix(flood, captured))
}

// TestCaptureStderrFDGivesUpWhenSomethingElseHoldsThePipe covers the case
// where our copy of the pipe's write end isn't the only one, as happens when
// something is forked while file descriptor 2 is the pipe: the end of the pipe
// never arrives, and waiting for it unconditionally would hang the process.
//
//nolint:paralleltest // Serial: redirects file descriptor 2, which is process-wide.
func TestCaptureStderrFDGivesUpWhenSomethingElseHoldsThePipe(t *testing.T) {
	var c = newStderrCapture()
	c.drainTimeout = 100 * time.Millisecond

	var before = stderrIdentity(t)

	var leaked int

	// Checked once the capture is done: a failed assertion in the goroutine
	// below would stop only the goroutine.
	var leakErr, writeErr error

	var done = make(chan string, 1)

	go func() {
		done <- c.capture(func() {
			// Stand in for the forked process: a copy of the write end that
			// outlives the call.
			leaked, leakErr = unix.Dup(unix.Stderr)
			if leakErr != nil {
				return
			}

			_, writeErr = unix.Write(unix.Stderr, []byte(alsaNoise))
		})
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("captureStderrFD did not give up on a pipe that stayed open")
	}

	require.NoError(t, leakErr)
	require.NoError(t, writeErr)
	assert.Equal(t, before, stderrIdentity(t), "stderr should have been restored")

	require.NoError(t, unix.Close(leaked))
}

// failRestores makes c's restores of file descriptor 2 fail, from the first
// one on (failures 1) or every one (failures -1), while letting the
// redirection itself through, so the capture is set up as usual.
func failRestores(c *stderrCapture, failures int) {
	var calls int

	c.dupOntoStderr = func(fd int) error {
		calls++

		if calls > 1 && (failures < 0 || calls-1 <= failures) {
			return unix.EBADF
		}

		return dupOntoStderr(fd)
	}
}

// captureNoise runs c.capture over a write of alsaNoise to file descriptor 2,
// failing the test if it doesn't return.
func captureNoise(t *testing.T, c *stderrCapture) string {
	t.Helper()

	var done = make(chan string, 1)

	go func() {
		done <- c.capture(func() {
			var _, err = unix.Write(unix.Stderr, []byte(alsaNoise))
			assert.NoError(t, err)
		})
	}()

	select {
	case captured := <-done:
		return captured
	case <-time.After(10 * time.Second):
		t.Fatal("captureStderrFD did not return after a failed restore")

		return ""
	}
}

// TestCaptureStderrFDSurvivesAFailedRestore checks the case where putting
// stderr back fails: file descriptor 2 is then still the pipe's write end, and
// unless that is released the reader never reaches the end of the pipe and the
// capture waits for it forever.
//
//nolint:paralleltest // Serial: redirects file descriptor 2, which is process-wide.
func TestCaptureStderrFDSurvivesAFailedRestore(t *testing.T) {
	var before = stderrIdentity(t)

	// A failed restore leaves file descriptor 2 pointing elsewhere, so keep a
	// copy of the real stderr to put back afterwards.
	var savedStderr, dupErr = unix.Dup(unix.Stderr)

	require.NoError(t, dupErr)

	var c = newStderrCapture()
	failRestores(c, 1)

	assert.Equal(t, alsaNoise, captureNoise(t, c))

	// File descriptor 2 is /dev/null now: open, so that the next file opened
	// isn't given it, and harmless.
	var null, nullErr = os.Stat(os.DevNull)

	require.NoError(t, nullErr)

	var stat unix.Stat_t

	require.NoError(t, unix.Fstat(unix.Stderr, &stat), "stderr should not be left closed")
	assert.True(t, os.SameFile(null, fileInfoOfFD(t, unix.Stderr)), "stderr should be /dev/null")

	require.NoError(t, dupOntoStderr(savedStderr))
	require.NoError(t, unix.Close(savedStderr))
	assert.Equal(t, before, stderrIdentity(t))
}

// TestCaptureStderrFDNeverLeavesStderrClosed checks that a failed restore
// doesn't close file descriptor 2 even for a moment.  Were it closed, the next
// file another goroutine opened would be given descriptor 2; restoring stderr
// over it afterwards leaves that goroutine holding descriptor 2 as its own,
// and its eventual Close takes the real stderr away from the whole process.
//
//nolint:paralleltest // Serial: redirects file descriptor 2, which is process-wide.
func TestCaptureStderrFDNeverLeavesStderrClosed(t *testing.T) {
	var savedStderr, dupErr = unix.Dup(unix.Stderr)

	require.NoError(t, dupErr)

	t.Cleanup(func() {
		assert.NoError(t, dupOntoStderr(savedStderr))
		assert.NoError(t, unix.Close(savedStderr))
	})

	// Open and close files as fast as possible alongside the captures,
	// noting any that are handed descriptor 2.
	var stop = make(chan struct{})

	var given = make(chan int, 1)

	go func() {
		var count int

		defer func() { given <- count }()

		for {
			select {
			case <-stop:
				return
			default:
			}

			var fd, err = unix.Open(os.DevNull, unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}

			if fd == unix.Stderr {
				count++
			}

			_ = unix.Close(fd)
		}
	}()

	for range 200 {
		var c = newStderrCapture()
		failRestores(c, 1)

		captureNoise(t, c)

		// Linux refuses to dup onto a descriptor another thread is part way
		// through being given, which only happens if the capture left it free.
		var err = dupOntoStderr(savedStderr)
		for errors.Is(err, unix.EBUSY) {
			err = dupOntoStderr(savedStderr)
		}

		require.NoError(t, err)
	}

	close(stop)

	assert.Zero(t, <-given, "another goroutine was handed file descriptor 2")
}

// TestCaptureStderrFDSurvivesEveryRestoreFailing checks the last resort: when
// neither the real stderr nor /dev/null can be put on file descriptor 2, it is
// closed to release the pipe, and something must be open there afterwards.
//
//nolint:paralleltest // Serial: redirects file descriptor 2, which is process-wide.
func TestCaptureStderrFDSurvivesEveryRestoreFailing(t *testing.T) {
	var before = stderrIdentity(t)

	var savedStderr, dupErr = unix.Dup(unix.Stderr)

	require.NoError(t, dupErr)

	var c = newStderrCapture()
	failRestores(c, -1)

	assert.Equal(t, alsaNoise, captureNoise(t, c))

	var stat unix.Stat_t

	assert.NoError(t, unix.Fstat(unix.Stderr, &stat), "stderr should not be left closed")

	require.NoError(t, dupOntoStderr(savedStderr))
	require.NoError(t, unix.Close(savedStderr))
	assert.Equal(t, before, stderrIdentity(t))
}

// fileInfoOfFD describes what descriptor fd refers to, for os.SameFile.
func fileInfoOfFD(t *testing.T, fd int) os.FileInfo {
	t.Helper()

	var dup, err = unix.Dup(fd)

	require.NoError(t, err)

	var f = os.NewFile(uintptr(dup), "fd")

	t.Cleanup(func() { _ = f.Close() })

	var info, statErr = f.Stat()

	require.NoError(t, statErr)

	return info
}

//nolint:paralleltest // Serial: redirects file descriptor 2, which is process-wide.
func TestCaptureStderrFDRestoresStderrAfterPanic(t *testing.T) {
	var before = stderrIdentity(t)

	assert.Panics(t, func() {
		captureStderrFD(func() {
			panic("native code went wrong")
		})
	})

	assert.Equal(t, before, stderrIdentity(t), "stderr should have been restored")
}

//nolint:paralleltest // Serial: captures os.Stdout and redirects file descriptor 2.
func TestQuietPortAudioHoldsBackNoiseUntilSomethingIsReported(t *testing.T) {
	var d = new(AudioDevices)

	var noisy = func() error {
		var _, err = unix.Write(unix.Stderr, []byte(alsaNoise))

		return err
	}

	// The noise itself goes nowhere, whether the call worked...
	var out = captureStdout(t, func() {
		require.NoError(t, d.quietPortAudio(noisy))
	})

	assert.NotContains(t, out, "cannot find card")

	// ...or not: printing is the caller's, after its own error message, so the
	// explanation follows the failure rather than preceding it.
	out = captureStdout(t, func() {
		require.Error(t, d.quietPortAudio(func() error {
			_ = noisy()

			return assert.AnError
		}))
	})

	assert.NotContains(t, out, "cannot find card")

	// What was kept is there for that caller...
	out = captureStdout(t, d.printAudioBackendNoise)

	assert.Contains(t, out, "cannot find card")

	// ...but only once, so a later unrelated failure doesn't repeat it.
	out = captureStdout(t, d.printAudioBackendNoise)

	assert.NotContains(t, out, "cannot find card")
}

//nolint:paralleltest // Serial: captures os.Stdout and redirects file descriptor 2.
func TestQuietPortAudioKeepsTheMostRecentNoise(t *testing.T) {
	// Each call captures and remembers under one lock, so the noise left for
	// printing is the latest, rather than whichever call happened to finish
	// publishing last.
	var d = new(AudioDevices)

	for _, message := range []string{"first\n", "second\n"} {
		require.NoError(t, d.quietPortAudio(func() error {
			var _, err = unix.Write(unix.Stderr, []byte(message))

			return err
		}))
	}

	var out = captureStdout(t, d.printAudioBackendNoise)

	assert.Contains(t, out, "second")
	assert.NotContains(t, out, "first")
}

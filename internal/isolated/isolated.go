// SPDX-License-Identifier: MIT

// Package isolated runs a test scenario in a child process first, so that
// a panic the library fails to isolate ends only that process and fails
// the test with its message, and then in the test's own process, for the
// scenario's checks and its coverage.
package isolated

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// childEnv names the test a child process runs.
const childEnv = "CANBUS_ISOLATED_CHILD"

// Run runs scenario in a child process running only t's test, and fails t
// when that process ends abnormally. When the child passed, Run runs
// scenario in this process too. In the child, Run only runs scenario.
func Run(t *testing.T, scenario func(t *testing.T)) {
	t.Helper()
	if os.Getenv(childEnv) == t.Name() {
		scenario(t)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"="+t.Name())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the scenario's process ended (%v): %s", err, firstFailure(out))
	}
	scenario(t)
}

// firstFailure returns the line of out that says why the child failed: a
// panic, or else the first test failure.
func firstFailure(out []byte) []byte {
	for _, mark := range [][]byte{[]byte("panic: "), []byte("_test.go:")} {
		if i := bytes.Index(out, mark); i >= 0 {
			line := out[bytes.LastIndexByte(out[:i], '\n')+1:]
			if j := bytes.IndexByte(line, '\n'); j >= 0 {
				line = line[:j]
			}
			return bytes.TrimSpace(line)
		}
	}
	return bytes.TrimSpace(out)
}

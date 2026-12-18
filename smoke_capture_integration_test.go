//go:build integration

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

const smokeCaptureChildEnv = "MODEL_ROUTER_TEST_PRIVATE_OUTPUT_CHILD"

func smokeCaptureCheck(t *testing.T, result string, want ...string) {
	t.Helper()
	if len(result) > smokeOutputLimit || !strings.HasPrefix(result, smokeOutputOmitted) ||
		strings.Count(result, smokeOutputOmitted) != 1 || strings.Contains(result, "fixture-output-old") {
		t.Fatalf("evidence was not a bounded marked tail: bytes=%d", len(result))
	}
	for _, part := range want {
		if !strings.Contains(result, part) {
			t.Fatalf("marked tail lost %s", part)
		}
	}
}

func TestSmokeOutputCaptureCopyAndConcurrentRead(t *testing.T) {
	var capture smokeSyncBuffer
	if _, ok := any(&capture).(io.ReaderFrom); ok {
		t.Fatal("capture exposes ReaderFrom, bypassing its synchronized Write")
	}
	if _, ok := any(&capture).(io.StringWriter); ok {
		t.Fatal("capture exposes WriteString, bypassing its synchronized Write")
	}
	input := "fixture-output-old\n" + strings.Repeat(strings.Repeat("x", 4095)+"\n", 1400) + "fixture-output-new\n"
	type result struct {
		n   int64
		err error
	}
	done := make(chan result, 1)
	start := make(chan struct{})
	go func() {
		<-start
		// Hide the source's WriterTo, so io.Copy would have called an
		// accidentally promoted destination ReadFrom in the old capture.
		n, err := io.Copy(&capture, struct{ io.Reader }{strings.NewReader(input)})
		done <- result{n, err}
	}()
	close(start)
	for range 16 {
		if sample := capture.String(); len(sample) > smokeOutputLimit {
			t.Fatalf("concurrent snapshot exceeded bound: %d", len(sample))
		}
		runtime.Gosched()
	}
	r := <-done
	if r.err != nil || r.n != int64(len(input)) {
		t.Fatalf("copy reported %d of %d bytes, err=%v", r.n, len(input), r.err)
	}
	smokeCaptureCheck(t, capture.String(), "fixture-output-new\n")
	// Exercise the other fast path as well: a WriterTo source writes one
	// oversized chunk in a single call. The destination must still cap it.
	if n, err := io.Copy(&capture, strings.NewReader(input)); err != nil || n != int64(len(input)) {
		t.Fatalf("source WriterTo copy reported %d of %d bytes, err=%v", n, len(input), err)
	}
	smokeCaptureCheck(t, capture.String(), "fixture-output-new\n")
}

func TestSmokeOutputCaptureChild(t *testing.T) {
	if os.Getenv(smokeCaptureChildEnv) != "1" {
		t.Skip("private stdout/stderr test fixture")
	}
	if _, err := fmt.Fprintln(os.Stdout, "fixture-output-old"); err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 4095) + "\n"
	for range 1400 {
		if _, err := io.WriteString(os.Stdout, line); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := fmt.Fprintln(os.Stdout, "fixture-stdout-new"); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(os.Stderr, "fixture-stderr-new"); err != nil {
		t.Fatal(err)
	}
}

func TestSmokeOutputCaptureExecBothStreams(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, executable, "-test.run=^TestSmokeOutputCaptureChild$", "-test.count=1")
	command.Dir = t.TempDir()
	command.Env = append(os.Environ(), smokeCaptureChildEnv+"=1")
	var capture smokeSyncBuffer
	command.Stdout, command.Stderr = &capture, &capture
	if err := command.Run(); err != nil {
		t.Fatalf("private output child failed: %v (captured %d bytes)", err, len(capture.String()))
	}
	smokeCaptureCheck(t, capture.String(), "fixture-stdout-new", "fixture-stderr-new")
}

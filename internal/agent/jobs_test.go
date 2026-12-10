package agent

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReadJobWaitsForExit(t *testing.T) {
	reg := NewJobRegistry()

	rec := &JobRecord{
		ID:           "1",
		Command:      "test-cmd",
		StartedAt:    time.Now(),
		UpdatedAt:    time.Now(),
		LastOutputAt: time.Now(),
		Status:       JobStatusRunning,
		Promoted:     true,
		doneCh:       make(chan struct{}),
	}
	reg.mu.Lock()
	reg.records["1"] = rec
	reg.mu.Unlock()

	go func() {
		time.Sleep(50 * time.Millisecond)
		_, _ = rec.writeOutput([]byte("first line\n"))

		time.Sleep(120 * time.Millisecond)
		_, _ = rec.writeOutput([]byte("second line\n"))
		rec.mu.Lock()
		code := 0
		now := time.Now()
		rec.ExitCode = &code
		rec.Status = JobStatusExited
		rec.CompletedAt = &now
		rec.LastOutputAt = now
		rec.mu.Unlock()
		close(rec.doneCh)
	}()

	waitMs := 2000
	content, meta, err := reg.ReadJob("1", nil, &waitMs, false)
	if err != nil {
		t.Fatalf("ReadJob failed: %v", err)
	}
	if meta["status"] != string(JobStatusExited) {
		t.Fatalf("expected status=%q, got %v", JobStatusExited, meta["status"])
	}
	if !strings.Contains(content, "first line") || !strings.Contains(content, "second line") {
		t.Fatalf("expected both lines in exit output, got:\n%s", content)
	}
}

func TestReadJobTimeoutWhileRunning(t *testing.T) {
	reg := NewJobRegistry()

	rec := &JobRecord{
		ID:           "2",
		Command:      "slow-cmd",
		StartedAt:    time.Now(),
		UpdatedAt:    time.Now(),
		LastOutputAt: time.Now(),
		Status:       JobStatusRunning,
		Promoted:     true,
		doneCh:       make(chan struct{}),
	}
	reg.mu.Lock()
	reg.records["2"] = rec
	reg.mu.Unlock()

	defer close(rec.doneCh)

	go func() {
		time.Sleep(30 * time.Millisecond)
		_, _ = rec.writeOutput([]byte("partial output\n"))
	}()

	waitMs := 150
	start := time.Now()
	content, meta, err := reg.ReadJob("2", nil, &waitMs, false)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ReadJob failed: %v", err)
	}
	if elapsed < 120*time.Millisecond {
		t.Fatalf("expected ReadJob to wait near timeout (150ms), returned in %v", elapsed)
	}
	if meta["status"] != string(JobStatusRunning) {
		t.Fatalf("expected status=%q, got %v", JobStatusRunning, meta["status"])
	}
	if !strings.Contains(content, "partial output") {
		t.Fatalf("expected partial output after timeout, got:\n%s", content)
	}
}

func TestTruncateMiddleAndRingBufferEviction(t *testing.T) {
	// 1. Standard middle truncation (head + cut note + tail, no file path).
	var sb strings.Builder
	for i := 1; i <= 3000; i++ {
		fmt.Fprintf(&sb, "line-%04d-payload-0123456789\n", i)
	}
	raw := []byte(sb.String())
	text, truncated := truncateMiddle(raw, 0, len(raw), 3000, nil, DefaultMaxReadBytes, DefaultMaxReadLines)
	if !truncated {
		t.Fatalf("expected output to be truncated")
	}
	if !strings.Contains(text, "line-0001") || !strings.Contains(text, "line-3000") {
		t.Fatalf("expected both head and tail preserved, got:\n%s", text[:200])
	}
	if !strings.Contains(text, "cut (") || strings.Contains(text, "full output saved to") {
		t.Fatalf("expected cut note without file path, got:\n%s", text)
	}

	// 2. Ring/sliding buffer eviction does not kill and preserves headSnapshot + latest tail.
	rec := &JobRecord{
		ID:             "3",
		Command:        "ring-test",
		StartedAt:      time.Now(),
		UpdatedAt:      time.Now(),
		LastOutputAt:   time.Now(),
		Status:         JobStatusRunning,
		maxBufferBytes: 4096,
		doneCh:         make(chan struct{}),
	}
	for i := 1; i <= 500; i++ {
		_, _ = rec.writeOutput([]byte(fmt.Sprintf("ring-line-%04d-abcdefghij\n", i)))
	}
	if rec.Status != JobStatusRunning {
		t.Fatalf("expected job to stay running after exceeding ring cap, got %s", rec.Status)
	}
	buf, baseOffset, totalBytes, totalNewlines, headSnap := rec.snapshotBuffer()
	if baseOffset <= 0 || len(buf) != 4096 || totalBytes <= 4096 {
		t.Fatalf("unexpected ring buffer state: len=%d base=%d total=%d", len(buf), baseOffset, totalBytes)
	}
	mid, trunc := truncateMiddle(buf, baseOffset, totalBytes, totalNewlines, headSnap, 2048, 100)
	if !trunc || !strings.Contains(mid, "ring-line-0001") || !strings.Contains(mid, "ring-line-0500") {
		t.Fatalf("expected evicted middle truncation to keep head and tail, got:\n%s", mid)
	}

	// 3. readTailRange reports evicted bytes cleanly.
	tailRes := readTailRange(buf, baseOffset, totalBytes, 0, 1024, 50)
	if !tailRes.truncated || !tailRes.evicted || tailRes.skippedBytes <= 0 || tailRes.nextOffset != totalBytes {
		t.Fatalf("unexpected readTailRange result: %+v", tailRes)
	}
	if !strings.Contains(tailRes.text, "ring-line-0500") {
		t.Fatalf("expected latest line in tail range, got:\n%s", tailRes.text)
	}
}

func TestShellSendInputAndNonZeroExit(t *testing.T) {
	reg := NewJobRegistry()
	_, shellPath := SelectShell("")
	wd := t.TempDir()

	// Non-zero exit code reported in foreground receipt.
	failCmd := "exit 7"
	if runtime.GOOS == "windows" && NormalizeShellName(shellPath) == "cmd" {
		failCmd = "exit /b 7"
	}
	out, meta, err := reg.ExecuteShellWithOptions(failCmd, wd, shellPath, intPtr(5000), false, "", nil)
	if err != nil {
		t.Fatalf("ExecuteShellWithOptions failed: %v", err)
	}
	if meta["exit"] != 7 {
		t.Fatalf("expected exit=7 in meta, got %v", meta)
	}
	if !strings.Contains(out, "Exit code: 7") {
		t.Fatalf("expected 'Exit code: 7' in foreground output, got:\n%s", out)
	}

	// Interactive command reading one line from stdin and echoing it.
	var interactiveCmd string
	if runtime.GOOS == "windows" {
		if NormalizeShellName(shellPath) == "cmd" {
			interactiveCmd = `set /p line= & echo GOT:%line%`
		} else {
			interactiveCmd = `$line = [Console]::In.ReadLine(); Write-Output ('GOT:' + $line)`
		}
	} else {
		interactiveCmd = "read line && echo GOT:$line"
	}
	bgOut, bgMeta, err := reg.ExecuteShellWithOptions(interactiveCmd, wd, shellPath, intPtr(0), true, "", nil)
	if err != nil {
		t.Fatalf("background start failed: %v", err)
	}
	jobID, _ := bgMeta["jobId"].(string)
	if jobID == "" || !strings.Contains(bgOut, "job ID:") {
		t.Fatalf("expected background receipt with job ID, got meta=%v out=%s", bgMeta, bgOut)
	}

	sendOut, sendMeta, err := reg.SendInput(jobID, "hello-stdin\n", intPtr(5000), false)
	if err != nil {
		t.Fatalf("SendInput failed: %v", err)
	}
	if !strings.Contains(sendOut, "Sent 12 bytes to stdin.") || !strings.Contains(sendOut, "GOT:hello-stdin") {
		t.Fatalf("unexpected SendInput output (meta=%v):\n%s", sendMeta, sendOut)
	}
	if sendMeta["status"] != string(JobStatusExited) {
		t.Fatalf("expected job to exit after stdin line, got meta=%v", sendMeta)
	}
}

func TestReadJobWaitForExitIndefinitely(t *testing.T) {
	reg := NewJobRegistry()

	rec := &JobRecord{
		ID:           "3",
		Command:      "long-cmd",
		StartedAt:    time.Now(),
		UpdatedAt:    time.Now(),
		LastOutputAt: time.Now(),
		Status:       JobStatusRunning,
		Promoted:     true,
		doneCh:       make(chan struct{}),
	}
	reg.mu.Lock()
	reg.records["3"] = rec
	reg.mu.Unlock()

	go func() {
		time.Sleep(180 * time.Millisecond)
		_, _ = rec.writeOutput([]byte("finally done\n"))
		rec.mu.Lock()
		code := 0
		now := time.Now()
		rec.ExitCode = &code
		rec.Status = JobStatusExited
		rec.CompletedAt = &now
		rec.LastOutputAt = now
		rec.mu.Unlock()
		close(rec.doneCh)
	}()

	// Even with timeout=10ms, waitForExit=true must ignore timeout and block until exit.
	shortTimeout := 10
	start := time.Now()
	content, meta, err := reg.ReadJob("3", nil, &shortTimeout, true)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ReadJob(waitForExit=true) failed: %v", err)
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("expected waitForExit=true to block until exit (~180ms), returned in %v", elapsed)
	}
	if meta["status"] != string(JobStatusExited) {
		t.Fatalf("expected status=%q, got %v", JobStatusExited, meta["status"])
	}
	if !strings.Contains(content, "finally done") {
		t.Fatalf("expected output to contain 'finally done', got:\n%s", content)
	}
}

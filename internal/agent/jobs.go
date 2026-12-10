package agent

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultInlineWaitMs     = 30_000
	DefaultBackgroundWaitMs = 5_000
	MaxTimeoutMs            = 15 * 60_000
	DefaultJobReadWaitMs    = 5_000
	MaxJobReadWaitMs        = MaxTimeoutMs
	StallAfterMs            = 30_000
	ExitSettleMs            = 200
	MaxJobs                 = 16
	MaxBufferBytes          = 64 * 1024 * 1024
	LogRetain               = 20
	DefaultMaxReadLines     = 2000
	DefaultMaxReadBytes     = 50 * 1024
)

type JobStatus string

const (
	JobStatusRunning JobStatus = "running"
	JobStatusExited  JobStatus = "exited"
	JobStatusKilled  JobStatus = "killed"
)

type JobRecord struct {
	mu           sync.Mutex
	ID           string
	PID          int
	Command      string
	Workdir      string
	Shell        string
	StartedAt    time.Time
	UpdatedAt    time.Time
	LastOutputAt time.Time
	CompletedAt  *time.Time
	Status       JobStatus
	ExitCode     *int
	KillReason   string // "", "user"
	SpawnError   string
	Promoted     bool
	Origin       string // "auto" | "explicit"

	buf            []byte
	baseOffset     int
	totalBytes     int
	totalNewlines  int
	headSnapshot   []byte
	maxBufferBytes int

	stdinMu sync.Mutex
	stdin   io.WriteCloser

	cmd    *exec.Cmd
	doneCh chan struct{}
}

func (r *JobRecord) bufferCap() int {
	if r.maxBufferBytes > 0 {
		return r.maxBufferBytes
	}
	return MaxBufferBytes
}

func (r *JobRecord) writeOutput(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	now := time.Now()
	r.LastOutputAt = now
	r.UpdatedAt = now
	r.totalBytes += len(p)
	r.totalNewlines += bytes.Count(p, []byte{'\n'})
	r.buf = append(r.buf, p...)

	capBytes := r.bufferCap()
	if len(r.buf) > capBytes {
		if len(r.headSnapshot) == 0 {
			snapLen := DefaultMaxReadBytes/2 + 4
			if snapLen > len(r.buf) {
				snapLen = len(r.buf)
			}
			r.headSnapshot = append([]byte(nil), r.buf[:snapLen]...)
		}
		drop := len(r.buf) - capBytes
		keep := make([]byte, capBytes)
		copy(keep, r.buf[drop:])
		r.buf = keep
		r.baseOffset += drop
	}
	r.mu.Unlock()
	return len(p), nil
}

func (r *JobRecord) closeStdin() {
	r.stdinMu.Lock()
	s := r.stdin
	r.stdin = nil
	r.stdinMu.Unlock()
	if s != nil {
		_ = s.Close()
	}
}

func (r *JobRecord) snapshotBuffer() (buf []byte, baseOffset, totalBytes, totalNewlines int, headSnapshot []byte) {
	r.mu.Lock()
	buf = append([]byte(nil), r.buf...)
	baseOffset = r.baseOffset
	totalBytes = r.totalBytes
	totalNewlines = r.totalNewlines
	if len(r.headSnapshot) > 0 {
		headSnapshot = append([]byte(nil), r.headSnapshot...)
	}
	r.mu.Unlock()
	return
}

type JobRegistry struct {
	mu      sync.Mutex
	records map[string]*JobRecord
	pending map[*JobRecord]struct{}
	cursors map[string]int
	nextID  int
}

func NewJobRegistry() *JobRegistry {
	return &JobRegistry{
		records: make(map[string]*JobRecord),
		pending: make(map[*JobRecord]struct{}),
		cursors: make(map[string]int),
		nextID:  1,
	}
}

func (reg *JobRegistry) RunningCount() int {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	count := len(reg.pending)
	for _, r := range reg.records {
		r.mu.Lock()
		if r.Status == JobStatusRunning {
			count++
		}
		r.mu.Unlock()
	}
	return count
}

func (reg *JobRegistry) ExecuteShell(command, workdir, shellPath string, timeoutMs *int, onStateChange func()) (string, map[string]any, error) {
	return reg.ExecuteShellWithOptions(command, workdir, shellPath, timeoutMs, false, "", onStateChange)
}

func (reg *JobRegistry) ExecuteShellWithEncoding(command, workdir, shellPath string, timeoutMs *int, encodingSpec string, onStateChange func()) (string, map[string]any, error) {
	return reg.ExecuteShellWithOptions(command, workdir, shellPath, timeoutMs, false, encodingSpec, onStateChange)
}

func (reg *JobRegistry) ExecuteShellWithOptions(command, workdir, shellPath string, timeoutMs *int, background bool, encodingSpec string, onStateChange func()) (string, map[string]any, error) {
	if strings.TrimSpace(command) == "" {
		return "", nil, fmt.Errorf("The shell tool was called with invalid arguments: `command` must be a non-empty string.")
	}
	if err := ValidateShellEncoding(encodingSpec); err != nil {
		return "", nil, fmt.Errorf("The shell tool was called with invalid arguments: %v", err)
	}
	if running := reg.RunningCount(); running >= MaxJobs {
		return "", nil, fmt.Errorf("Background job limit reached (%d/%d). Use manage_job with action \"list\" and \"kill\" to stop a running job first.", running, MaxJobs)
	}

	waitMs := DefaultInlineWaitMs
	origin := "auto"
	if background {
		waitMs = DefaultBackgroundWaitMs
		origin = "explicit"
	}
	if timeoutMs != nil {
		if *timeoutMs < 0 {
			return "", nil, fmt.Errorf("The shell tool was called with invalid arguments: `timeout` must be a non-negative number.")
		}
		waitMs = *timeoutMs
		if waitMs > MaxTimeoutMs {
			waitMs = MaxTimeoutMs
		}
	}

	now := time.Now()
	rec := &JobRecord{
		Command:      command,
		Workdir:      workdir,
		Shell:        shellPath,
		StartedAt:    now,
		UpdatedAt:    now,
		LastOutputAt: now,
		Status:       JobStatusRunning,
		Origin:       origin,
		doneCh:       make(chan struct{}),
	}

	cmd := BuildShellCommand(shellPath, command, workdir)
	if stdinPipe, err := cmd.StdinPipe(); err == nil {
		rec.stdin = stdinPipe
	}
	stdoutWriter := newShellStreamWriter(rec, encodingSpec)
	stderrWriter := newShellStreamWriter(rec, encodingSpec)
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter
	rec.cmd = cmd

	if err := cmd.Start(); err != nil {
		rec.closeStdin()
		stdoutWriter.Close()
		stderrWriter.Close()
		nowEnd := time.Now()
		exitCode := 1
		rec.SpawnError = err.Error()
		rec.Status = JobStatusExited
		rec.ExitCode = &exitCode
		rec.CompletedAt = &nowEnd
		close(rec.doneCh)
		return reg.foregroundResult(rec)
	}
	if cmd.Process != nil {
		rec.PID = cmd.Process.Pid
	}

	reg.mu.Lock()
	reg.pending[rec] = struct{}{}
	reg.mu.Unlock()

	go func() {
		err := cmd.Wait()
		stdoutWriter.Close()
		stderrWriter.Close()
		rec.closeStdin()
		time.Sleep(ExitSettleMs * time.Millisecond)

		reg.mu.Lock()
		delete(reg.pending, rec)
		reg.mu.Unlock()

		rec.mu.Lock()
		nowEnd := time.Now()
		rec.UpdatedAt = nowEnd
		if rec.CompletedAt == nil {
			rec.CompletedAt = &nowEnd
		}
		code := 0
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
			} else {
				code = -1
			}
		}
		rec.ExitCode = &code
		if rec.Status == JobStatusRunning {
			rec.Status = JobStatusExited
		}
		promoted := rec.Promoted
		rec.mu.Unlock()
		close(rec.doneCh)
		if promoted {
			reg.prune()
			if onStateChange != nil {
				onStateChange()
			}
		}
	}()

	if waitMs == 0 {
		reg.promote(rec, origin)
		if onStateChange != nil {
			onStateChange()
		}
		return reg.backgroundResult(rec, origin, waitMs)
	}

	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()

	select {
	case <-rec.doneCh:
		return reg.foregroundResult(rec)
	case <-timer.C:
		reg.promote(rec, origin)
		if onStateChange != nil {
			onStateChange()
		}
		return reg.backgroundResult(rec, origin, waitMs)
	}
}

func (reg *JobRegistry) promote(rec *JobRecord, origin string) {
	reg.mu.Lock()
	delete(reg.pending, rec)
	id := fmt.Sprintf("%d", reg.nextID)
	reg.nextID++
	rec.mu.Lock()
	rec.ID = id
	rec.Promoted = true
	rec.Origin = origin
	rec.UpdatedAt = time.Now()
	rec.mu.Unlock()
	reg.records[id] = rec
	reg.mu.Unlock()
}

func (reg *JobRegistry) KillAll() {
	reg.mu.Lock()
	ids := make([]string, 0, len(reg.records))
	for id := range reg.records {
		ids = append(ids, id)
	}
	pendingRecs := make([]*JobRecord, 0, len(reg.pending))
	for r := range reg.pending {
		pendingRecs = append(pendingRecs, r)
	}
	reg.pending = make(map[*JobRecord]struct{})
	reg.mu.Unlock()

	for _, id := range ids {
		_, _, _ = reg.KillJob(id, nil)
	}
	for _, r := range pendingRecs {
		r.closeStdin()
		r.mu.Lock()
		pid := r.PID
		r.mu.Unlock()
		KillProcessTree(pid)
	}
}

func (reg *JobRegistry) foregroundResult(rec *JobRecord) (string, map[string]any, error) {
	buf, baseOffset, totalBytes, totalNewlines, headSnapshot := rec.snapshotBuffer()
	formatted, truncated := truncateMiddle(buf, baseOffset, totalBytes, totalNewlines, headSnapshot, DefaultMaxReadBytes, DefaultMaxReadLines)

	rec.mu.Lock()
	exitCode := rec.ExitCode
	spawnErr := rec.SpawnError
	pid := rec.PID
	rec.mu.Unlock()

	var survivors *bool
	if pid > 0 {
		survivors = IsProcessGroupAlive(pid)
	}

	parts := make([]string, 0, 3)
	text := strings.TrimRight(formatted, " \t\r\n")
	if text == "" {
		if spawnErr != "" {
			text = spawnErr
		} else {
			text = noOutputLabel(exitCode)
		}
	}
	parts = append(parts, text)
	if survivors != nil && *survivors {
		parts = append(parts, "Note: the tracked process exited but its process group still has running members; they are not tracked as a job, stop them manually if needed.")
	}
	if notice := exitNoticeLabel(exitCode); notice != "" {
		parts = append(parts, notice)
	}

	meta := map[string]any{
		"status":    "completed",
		"truncated": truncated,
	}
	if exitCode != nil {
		meta["exit"] = *exitCode
	}
	return strings.Join(parts, "\n\n"), meta, nil
}

func (reg *JobRegistry) backgroundResult(rec *JobRecord, origin string, waitMs int) (string, map[string]any, error) {
	rec.mu.Lock()
	running := rec.Status == JobStatusRunning
	id := rec.ID
	pid := rec.PID
	status := rec.Status
	spawnErr := rec.SpawnError
	rec.mu.Unlock()

	if !running {
		// Command exited right at promotion time: return a clean completed result.
		return reg.foregroundResult(rec)
	}

	buf, baseOffset, totalBytes, _, _ := rec.snapshotBuffer()
	chunkMaxBytes := DefaultMaxReadBytes - 4096
	chunkMaxLines := DefaultMaxReadLines - 16
	res := readTailRange(buf, baseOffset, totalBytes, 0, chunkMaxBytes, chunkMaxLines)
	if totalBytes > 0 {
		reg.setCursor(id, res.nextOffset)
	}

	header := []string{fmt.Sprintf("Command moved to the background (job ID: %s).", id)}
	if pid > 0 {
		header = append(header, fmt.Sprintf("PID: %d", pid))
	}
	if origin == "auto" && waitMs > 0 {
		header = append(header, "", fmt.Sprintf("The command did not finish within %g seconds and was moved to the background. Do not start another copy while it is running.", float64(waitMs)/1000.0))
	}

	sections := []string{strings.Join(header, "\n")}
	skip := skippedNotice(res.skippedStart, res.skippedEnd, res.skippedBytes, res.evicted)
	body := strings.TrimRight(res.text, " \t\r\n")
	if body == "" {
		body = strings.TrimRight(spawnErr, " \t\r\n")
	}
	if skip != "" || body != "" {
		var bodyParts []string
		if skip != "" {
			bodyParts = append(bodyParts, skip)
		}
		if body != "" {
			bodyParts = append(bodyParts, body)
		}
		sections = append(sections, strings.Join(bodyParts, "\n"))
	}
	sections = append(sections, `Background jobs do not send automatic completion notifications. Use manage_job with action "read" (pass wait_for_exit: true to block until exit) to check output or wait for exit, "send_input" to write to stdin, or "kill" to stop the job.`)

	meta := map[string]any{
		"jobId":      id,
		"background": true,
		"status":     string(status),
		"truncated":  res.truncated,
		"nextOffset": res.nextOffset,
	}
	if pid > 0 {
		meta["pid"] = pid
	}
	return strings.Join(sections, "\n\n"), meta, nil
}

func (reg *JobRegistry) ListJobs() (string, map[string]any) {
	reg.mu.Lock()
	entries := make([]*JobRecord, 0, len(reg.records))
	for _, r := range reg.records {
		entries = append(entries, r)
	}
	reg.mu.Unlock()

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].StartedAt.Before(entries[j].StartedAt)
	})

	running := 0
	for _, r := range entries {
		r.mu.Lock()
		if r.Status == JobStatusRunning {
			running++
		}
		r.mu.Unlock()
	}

	if len(entries) == 0 {
		return "No background jobs in this session.", map[string]any{
			"count":     0,
			"running":   0,
			"max":       MaxJobs,
			"truncated": false,
		}
	}

	lines := []string{fmt.Sprintf("Background jobs in this session (%d/%d running):", running, MaxJobs)}
	now := time.Now()
	for _, r := range entries {
		r.mu.Lock()
		end := now
		if r.Status != JobStatusRunning && r.CompletedAt != nil {
			end = *r.CompletedAt
		}
		elapsed := FormatElapsed(end.Sub(r.StartedAt))
		cmdDisplay := displayCommand(r.Command, 60)
		if r.Status == JobStatusRunning {
			pidText := ""
			if r.PID > 0 {
				pidText = fmt.Sprintf("  pid:%d", r.PID)
			}
			lines = append(lines, fmt.Sprintf("  %s  running  %s%s  %s", r.ID, elapsed, pidText, cmdDisplay))
		} else {
			detail := ""
			if r.Status != JobStatusKilled {
				detail = fmt.Sprintf("  (exit %s)", exitCodeStr(r.ExitCode))
			}
			lines = append(lines, fmt.Sprintf("  %s  %s  %s  %s%s", r.ID, r.Status, elapsed, cmdDisplay, detail))
		}
		r.mu.Unlock()
	}

	return strings.Join(lines, "\n"), map[string]any{
		"count":     len(entries),
		"running":   running,
		"max":       MaxJobs,
		"truncated": false,
	}
}

func (reg *JobRegistry) SendInput(id string, input string, timeoutMs *int, waitForExit bool) (string, map[string]any, error) {
	id = normalizeJobID(id)
	rec := reg.get(id)
	if rec == nil {
		return "", nil, fmt.Errorf("Unknown job ID: %s. Use manage_job with action \"list\" to see tracked jobs.", id)
	}
	rec.mu.Lock()
	status := rec.Status
	rec.mu.Unlock()
	if status != JobStatusRunning {
		return "", nil, fmt.Errorf("Job %s is not running (status: %s).", id, status)
	}

	rec.stdinMu.Lock()
	stdin := rec.stdin
	if stdin == nil {
		rec.stdinMu.Unlock()
		return "", nil, fmt.Errorf("Job %s stdin is closed and cannot accept input.", id)
	}
	n, err := stdin.Write([]byte(input))
	rec.stdinMu.Unlock()
	if err != nil {
		return "", nil, fmt.Errorf("Failed to write to job %s stdin: %v", id, err)
	}

	return reg.readJobInternal(id, nil, timeoutMs, waitForExit, &n)
}

func (reg *JobRegistry) ReadJob(id string, offset *int, timeoutMs *int, waitForExit bool) (string, map[string]any, error) {
	return reg.readJobInternal(id, offset, timeoutMs, waitForExit, nil)
}

func (reg *JobRegistry) readJobInternal(id string, offset *int, timeoutMs *int, waitForExit bool, sentBytes *int) (string, map[string]any, error) {
	id = normalizeJobID(id)
	rec := reg.get(id)
	if rec == nil {
		return "", nil, fmt.Errorf("Unknown job ID: %s. Use manage_job with action \"list\" to see tracked jobs.", id)
	}
	if offset != nil && *offset < 0 {
		return "", nil, fmt.Errorf("The manage_job tool was called with invalid arguments: `offset` must be a non-negative integer.")
	}

	waitMs := DefaultJobReadWaitMs
	if timeoutMs != nil {
		if *timeoutMs < 0 {
			return "", nil, fmt.Errorf("The manage_job tool was called with invalid arguments: `timeout` must be a non-negative number.")
		}
		waitMs = *timeoutMs
		if waitMs > MaxJobReadWaitMs {
			waitMs = MaxJobReadWaitMs
		}
	}

	rec.mu.Lock()
	alive := rec.Status == JobStatusRunning
	rec.mu.Unlock()

	if alive {
		if waitForExit {
			<-rec.doneCh
		} else if waitMs > 0 {
			timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
			select {
			case <-rec.doneCh:
				timer.Stop()
			case <-timer.C:
			}
		}
	}

	buf, baseOffset, totalBytes, _, _ := rec.snapshotBuffer()

	rec.mu.Lock()
	running := rec.Status == JobStatusRunning
	status := rec.Status
	exitCode := rec.ExitCode
	pid := rec.PID
	startedAt := rec.StartedAt
	lastOutputAt := rec.LastOutputAt
	spawnErr := rec.SpawnError
	rec.mu.Unlock()

	elapsed := time.Since(startedAt)
	silentFor := time.Since(lastOutputAt)
	if silentFor < 0 {
		silentFor = 0
	}

	chunkMaxBytes := DefaultMaxReadBytes - 4096
	chunkMaxLines := DefaultMaxReadLines - 16

	var (
		text         string
		nextOffset   int
		skippedStart int
		skippedEnd   int
		skippedBytes int
		evicted      bool
		pendingBytes int
		truncated    bool
	)

	if offset != nil {
		start := *offset
		text, nextOffset, skippedStart, skippedEnd, skippedBytes, evicted = readChunkFromBytes(buf, baseOffset, totalBytes, start, chunkMaxBytes, chunkMaxLines)
		if len(text) > 0 || skippedBytes > 0 {
			reg.setCursor(id, nextOffset)
		} else {
			nextOffset = start
		}
		if totalBytes > nextOffset {
			pendingBytes = totalBytes - nextOffset
		}
		truncated = pendingBytes > 0 || skippedBytes > 0
	} else {
		start := reg.getCursor(id)
		res := readTailRange(buf, baseOffset, totalBytes, start, chunkMaxBytes, chunkMaxLines)
		text = res.text
		nextOffset = res.nextOffset
		skippedStart = res.skippedStart
		skippedEnd = res.skippedEnd
		skippedBytes = res.skippedBytes
		evicted = res.evicted
		truncated = res.truncated
		if totalBytes > start {
			reg.setCursor(id, nextOffset)
		}
	}

	if !running {
		body := text
		if body == "" {
			body = reg.jobTail(rec, 40, 8192)
			if body == "" {
				body = spawnErr
			}
		}
		var survivors *bool
		if status != JobStatusKilled && pid > 0 {
			survivors = IsProcessGroupAlive(pid)
		}
		content := formatExitReceipt(rec, body, skippedStart, skippedEnd, skippedBytes, evicted, pendingBytes, status == JobStatusKilled, false, survivors, sentBytes)
		meta := map[string]any{
			"jobId":      id,
			"status":     string(status),
			"truncated":  truncated,
			"nextOffset": nextOffset,
		}
		if exitCode != nil {
			meta["exit"] = *exitCode
		}
		return content, meta, nil
	}

	if text == "" && silentFor.Milliseconds() >= StallAfterMs {
		silentSec := int(silentFor.Seconds())
		pidPart := ""
		if pid > 0 {
			pidPart = fmt.Sprintf(", PID %d", pid)
		}
		lines := []string{
			fmt.Sprintf("Job %s is running (%s%s) — no output for %ds (may be waiting for input or stalled).", id, FormatElapsed(elapsed), pidPart, silentSec),
		}
		if sentBytes != nil {
			lines = append(lines, fmt.Sprintf("Sent %s to stdin.", formatByteSize(*sentBytes)))
		}
		lines = append(lines, fmt.Sprintf("nextOffset: %d", nextOffset))
		lines = append(lines, `Use manage_job with action "send_input" or "kill", or wait longer.`)
		meta := map[string]any{
			"jobId":       id,
			"status":      "stalled",
			"truncated":   false,
			"nextOffset":  nextOffset,
			"silentForMs": silentFor.Milliseconds(),
		}
		if pid > 0 {
			meta["pid"] = pid
		}
		return strings.Join(lines, "\n"), meta, nil
	}

	pidPart := ""
	if pid > 0 {
		pidPart = fmt.Sprintf(", PID %d", pid)
	}
	lines := []string{fmt.Sprintf("Job %s is running (%s%s).", id, FormatElapsed(elapsed), pidPart)}
	if sentBytes != nil {
		lines = append(lines, fmt.Sprintf("Sent %s to stdin.", formatByteSize(*sentBytes)))
	}
	lines = append(lines, fmt.Sprintf("nextOffset: %d", nextOffset))
	if skip := skippedNotice(skippedStart, skippedEnd, skippedBytes, evicted); skip != "" {
		lines = append(lines, skip)
	}
	if pending := pendingNotice(pendingBytes); pending != "" {
		lines = append(lines, pending)
	}
	trimmed := strings.TrimRight(text, " \t\r\n")
	if trimmed == "" {
		trimmed = "(no new output)"
	}
	lines = append(lines, "", trimmed)

	meta := map[string]any{
		"jobId":       id,
		"status":      string(status),
		"truncated":   truncated,
		"nextOffset":  nextOffset,
		"silentForMs": silentFor.Milliseconds(),
	}
	if pid > 0 {
		meta["pid"] = pid
	}
	return strings.Join(lines, "\n"), meta, nil
}

func (reg *JobRegistry) KillJob(id string, onStateChange func()) (string, map[string]any, error) {
	id = normalizeJobID(id)
	rec := reg.get(id)
	if rec == nil {
		return "", nil, fmt.Errorf("Unknown job ID: %s. Use manage_job with action \"list\" to see tracked jobs.", id)
	}

	rec.mu.Lock()
	priorStatus := rec.Status
	pid := rec.PID
	if rec.Status == JobStatusRunning {
		rec.Status = JobStatusKilled
		rec.KillReason = "user"
		now := time.Now()
		rec.UpdatedAt = now
		rec.CompletedAt = &now
	}
	rec.mu.Unlock()

	if priorStatus == JobStatusRunning {
		rec.closeStdin()
		KillProcessTree(pid)
		select {
		case <-rec.doneCh:
		case <-time.After(3 * time.Second):
		}
		reg.prune()
		if onStateChange != nil {
			onStateChange()
		}
	}

	// Read only unread output (never replay already-read tail on kill).
	buf, baseOffset, totalBytes, _, _ := rec.snapshotBuffer()
	start := reg.getCursor(id)
	chunkMaxBytes := DefaultMaxReadBytes - 4096
	chunkMaxLines := DefaultMaxReadLines - 16
	res := readTailRange(buf, baseOffset, totalBytes, start, chunkMaxBytes, chunkMaxLines)
	if totalBytes > start {
		reg.setCursor(id, res.nextOffset)
	}

	rec.mu.Lock()
	status := rec.Status
	exitCode := rec.ExitCode
	spawnErr := rec.SpawnError
	rec.mu.Unlock()

	body := res.text
	if body == "" {
		body = spawnErr
	}

	meta := map[string]any{
		"jobId":     id,
		"status":    string(status),
		"truncated": res.truncated,
	}
	if exitCode != nil {
		meta["exit"] = *exitCode
	}

	if priorStatus == JobStatusRunning && status == JobStatusKilled {
		lines := []string{fmt.Sprintf("Stopped job %s (%s).", id, KillTargetDescription(pid))}
		if pid > 0 {
			if survivors := IsProcessGroupAlive(pid); survivors != nil && *survivors {
				lines = append(lines, "Note: some process group members are still alive; the signal did not reach them.")
			}
		}
		if skip := skippedNotice(res.skippedStart, res.skippedEnd, res.skippedBytes, res.evicted); skip != "" {
			lines = append(lines, skip)
		}
		trimmed := strings.TrimRight(body, " \t\r\n")
		if trimmed != "" {
			lines = append(lines, "", trimmed)
		}
		return strings.Join(lines, "\n"), meta, nil
	}

	var survivors *bool
	if status != JobStatusKilled && pid > 0 {
		survivors = IsProcessGroupAlive(pid)
	}
	return formatExitReceipt(rec, body, res.skippedStart, res.skippedEnd, res.skippedBytes, res.evicted, 0, status == JobStatusKilled, true, survivors, nil), meta, nil
}

func formatExitReceipt(rec *JobRecord, body string, skippedStart, skippedEnd, skippedBytes int, evicted bool, pendingBytes int, killed, alreadyFinished bool, groupSurvivors *bool, sentBytes *int) string {
	rec.mu.Lock()
	end := time.Now()
	if rec.CompletedAt != nil {
		end = *rec.CompletedAt
	}
	elapsed := FormatElapsed(end.Sub(rec.StartedAt))
	codeStr := exitCodeStr(rec.ExitCode)
	id := rec.ID
	rec.mu.Unlock()

	prefix := ""
	if alreadyFinished {
		prefix = "had already "
	}
	var head string
	if killed {
		head = fmt.Sprintf("Job %s %sstopped after %s.", id, prefix, elapsed)
	} else {
		head = fmt.Sprintf("Job %s %sexited with code %s after %s.", id, prefix, codeStr, elapsed)
	}

	lines := []string{head}
	if sentBytes != nil {
		lines = append(lines, fmt.Sprintf("Sent %s to stdin.", formatByteSize(*sentBytes)))
	}
	if groupSurvivors != nil && *groupSurvivors {
		lines = append(lines, "Note: the tracked process exited but its process group still has running members; they are not tracked, stop them manually if needed.")
	}
	if skip := skippedNotice(skippedStart, skippedEnd, skippedBytes, evicted); skip != "" {
		lines = append(lines, skip)
	}
	if pending := pendingNotice(pendingBytes); pending != "" {
		lines = append(lines, pending)
	}
	trimmed := strings.TrimRight(body, " \t\r\n")
	if trimmed != "" {
		lines = append(lines, "", trimmed)
	}
	return strings.Join(lines, "\n")
}

func noOutputLabel(exitCode *int) string {
	if exitCode != nil && *exitCode == 0 {
		return "(no output, exit code 0)"
	}
	return "(no output)"
}

func exitCodeStr(exitCode *int) string {
	if exitCode != nil {
		return strconv.Itoa(*exitCode)
	}
	return "unknown"
}

func exitNoticeLabel(exitCode *int) string {
	if exitCode != nil && *exitCode != 0 {
		return fmt.Sprintf("Exit code: %d", *exitCode)
	}
	return ""
}

func skippedNotice(skippedStart, skippedEnd, skippedBytes int, evicted bool) string {
	if skippedBytes <= 0 {
		return ""
	}
	if evicted {
		return fmt.Sprintf("[skipped bytes %d-%d (%s); earlier output evicted from buffer]", skippedStart, skippedEnd, formatByteSize(skippedBytes))
	}
	return fmt.Sprintf("[skipped bytes %d-%d (%s); pass offset to read earlier output]", skippedStart, skippedEnd, formatByteSize(skippedBytes))
}

func pendingNotice(pendingBytes int) string {
	if pendingBytes <= 0 {
		return ""
	}
	return fmt.Sprintf("[%s unread remaining; call manage_job with action \"read\" to continue]", formatByteSize(pendingBytes))
}

func (reg *JobRegistry) jobTail(rec *JobRecord, maxLines, maxBytes int) string {
	rec.mu.Lock()
	data := rec.buf
	if len(data) > maxBytes {
		start := len(data) - maxBytes
		slice := data[start:]
		if idx := bytes.IndexByte(slice, '\n'); idx >= 0 {
			slice = slice[idx+1:]
		} else {
			for len(slice) > 0 && (slice[0]&0xc0) == 0x80 {
				slice = slice[1:]
			}
		}
		data = slice
	}
	text := string(data)
	rec.mu.Unlock()

	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines && len(text) <= maxBytes {
		return text
	}
	var out []string
	bytesCount := 0
	for i := len(lines) - 1; i >= 0 && len(out) < maxLines; i-- {
		sz := len(lines[i])
		if len(out) > 0 {
			sz++
		}
		if bytesCount+sz > maxBytes {
			if len(out) == 0 {
				b := []byte(lines[i])
				st := len(b) - maxBytes
				if st < 0 {
					st = 0
				}
				for st < len(b) && (b[st]&0xc0) == 0x80 {
					st++
				}
				out = append(out, string(b[st:]))
			}
			break
		}
		out = append(out, lines[i])
		bytesCount += sz
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return strings.Join(out, "\n")
}

func (reg *JobRegistry) get(id string) *JobRecord {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return reg.records[id]
}

func (reg *JobRegistry) getCursor(id string) int {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return reg.cursors[id]
}

func (reg *JobRegistry) setCursor(id string, offset int) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if offset < 0 {
		offset = 0
	}
	reg.cursors[id] = offset
}

func (reg *JobRegistry) prune() {
	reg.mu.Lock()
	defer reg.mu.Unlock()

	var finished []*JobRecord
	for _, r := range reg.records {
		r.mu.Lock()
		done := r.Status != JobStatusRunning
		r.mu.Unlock()
		if done {
			finished = append(finished, r)
		}
	}
	if len(finished) <= LogRetain {
		return
	}
	sort.Slice(finished, func(i, j int) bool {
		return finished[i].StartedAt.After(finished[j].StartedAt)
	})
	for _, r := range finished[LogRetain:] {
		delete(reg.records, r.ID)
		delete(reg.cursors, r.ID)
	}
}

func parseJobIDParam(raw any, action string) (string, error) {
	if raw == nil {
		return "", fmt.Errorf("Missing required argument `id` for manage_job action %q.", action)
	}
	switch v := raw.(type) {
	case string:
		trimmed := normalizeJobID(v)
		if trimmed == "" {
			return "", fmt.Errorf("Invalid job ID: empty string.")
		}
		return trimmed, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return "", fmt.Errorf("Invalid job ID: expected a non-empty string.")
		}
		return strconv.FormatInt(int64(v), 10), nil
	case int:
		return strconv.Itoa(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	default:
		return "", fmt.Errorf("Invalid job ID: expected a non-empty string.")
	}
}

func normalizeJobID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "#")
	return s
}

func displayCommand(cmd string, max int) string {
	fields := strings.Fields(cmd)
	single := strings.Join(fields, " ")
	if len(single) <= max {
		return single
	}
	return single[:max-3] + "..."
}

func FormatElapsed(d time.Duration) string {
	total := int(d.Seconds())
	if total < 0 {
		total = 0
	}
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%dh%02dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm%02ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func intPtr(v int) *int {
	return &v
}

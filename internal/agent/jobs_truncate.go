package agent

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"
)

func formatByteSize(n int) string {
	if n < 0 {
		n = 0
	}
	kb := float64(n) / 1024.0
	if kb < 1 {
		if n == 1 {
			return "1 byte"
		}
		return fmt.Sprintf("%d bytes", n)
	}
	if kb > 1024 {
		return fmt.Sprintf("%.1f MB", kb/1024.0)
	}
	return fmt.Sprintf("%d KB", int(kb+0.5))
}

// splitUTF8Char finds a multi-byte UTF-8 character crossing byte offset cut.
func splitUTF8Char(data []byte, cut int) (start, end int, ok bool) {
	minStart := cut - 3
	if minStart < 0 {
		minStart = 0
	}
	for s := cut - 1; s >= minStart; s-- {
		lead := data[s]
		if (lead & 0xc0) == 0x80 {
			continue
		}
		if lead < 0xc2 || lead > 0xf4 {
			return 0, 0, false
		}
		var width int
		if lead < 0xe0 {
			width = 2
		} else if lead < 0xf0 {
			width = 3
		} else {
			width = 4
		}
		e := s + width
		if e <= cut || e > len(data) {
			return 0, 0, false
		}
		if utf8.Valid(data[s:e]) {
			return s, e, true
		}
		return 0, 0, false
	}
	return 0, 0, false
}

func headEndOffset(data []byte, limit, maxLines int, whole bool, tailStart int) int {
	bound := limit
	if bound > len(data) {
		bound = len(data)
	}
	if bound <= 0 {
		return 0
	}
	end := 0
	for line := 0; line < maxLines; line++ {
		idx := bytes.IndexByte(data[end:], '\n')
		if idx == -1 || end+idx >= bound {
			if whole {
				return bound
			}
			if bound < len(data) && data[bound] == '\n' && bound+1 < tailStart {
				return bound + 1
			}
			lineEnd := bytes.LastIndexByte(data[:bound], '\n') + 1
			if lineEnd > bound/2 {
				return lineEnd
			}
			if bound > 0 && bound < len(data) && data[bound-1] == '\r' && data[bound] == '\n' {
				return bound - 1
			}
			if s, _, ok := splitUTF8Char(data, bound); ok {
				return s
			}
			return bound
		}
		end = end + idx + 1
	}
	return end
}

func tailStartOffset(data []byte, from, maxLines int) int {
	minFrom := from
	if minFrom < 0 {
		minFrom = 0
	}
	if minFrom > len(data) {
		minFrom = len(data)
	}
	if maxLines == 0 || minFrom >= len(data) {
		return len(data)
	}
	start := len(data)
	if start > 0 && data[start-1] == '\n' {
		start--
	}
	for line := 0; line < maxLines; line++ {
		prev := -1
		if start > 0 {
			prev = bytes.LastIndexByte(data[:start], '\n')
		}
		if prev < minFrom-1 {
			if minFrom == 0 || data[minFrom-1] == '\n' {
				return minFrom
			}
			idx := bytes.IndexByte(data[minFrom:], '\n')
			if idx >= 0 {
				lineStart := minFrom + idx + 1
				if lineStart < len(data) && lineStart-minFrom < (len(data)-minFrom)/2 {
					return lineStart
				}
			}
			if _, e, ok := splitUTF8Char(data, minFrom); ok {
				return e
			}
			return minFrom
		}
		start = prev
	}
	return start + 1
}

func middleCutNote(startBuf, endBuf []byte, endCutsLine bool, cutBytes int, totalLines int, knownTotal bool) string {
	size := formatByteSize(cutBytes)
	if !knownTotal {
		return fmt.Sprintf("[%s cut]", size)
	}
	first := bytes.Count(startBuf, []byte{'\n'}) + 1
	endLines := bytes.Count(endBuf, []byte{'\n'})
	if len(endBuf) > 0 && endBuf[len(endBuf)-1] != '\n' {
		endLines++
	}
	last := totalLines - endLines
	if endCutsLine {
		last++
	}
	if last < first {
		last = first
	}
	partly := (len(startBuf) > 0 && startBuf[len(startBuf)-1] != '\n') || endCutsLine
	var rangeStr string
	if first == last {
		rangeStr = fmt.Sprintf("line %d", first)
	} else {
		rangeStr = fmt.Sprintf("lines %d-%d", first, last)
	}
	prefix := ""
	if partly {
		prefix = "part of "
	}
	return fmt.Sprintf("[%s%s of %d cut (%s)]", prefix, rangeStr, totalLines, size)
}

// truncateMiddle keeps the head and tail of oversized output (up to half of
// maxBytes / maxLines each) and inserts a cut note without referencing any disk file.
// When earlier bytes were evicted from the sliding buffer (baseOffset > 0), headSnapshot
// supplies the preserved head bytes while buf supplies the tail bytes.
func truncateMiddle(buf []byte, baseOffset, totalBytes, totalNewlines int, headSnapshot []byte, maxBytes, maxLines int) (string, bool) {
	if totalBytes == 0 {
		return "", false
	}

	// Fast path: nothing evicted and fits within both byte and line limits.
	if baseOffset == 0 && len(buf) <= maxBytes {
		nl := bytes.Count(buf, []byte{'\n'})
		lineCount := nl
		if len(buf) > 0 && buf[len(buf)-1] != '\n' {
			lineCount++
		}
		if lineCount <= maxLines {
			return string(buf), false
		}
	}

	headCap := (maxBytes + 1) / 2
	if headCap > totalBytes {
		headCap = totalBytes
	}
	tailCap := maxBytes / 2
	headLines := (maxLines + 1) / 2
	tailLines := maxLines / 2

	var headSource []byte
	if baseOffset == 0 {
		end := headCap + 4
		if end > len(buf) {
			end = len(buf)
		}
		headSource = buf[:end]
	} else {
		headSource = headSnapshot
	}

	tailTargetAbs := totalBytes - tailCap
	if tailTargetAbs < 0 {
		tailTargetAbs = 0
	}

	var startBuf []byte
	if len(headSource) > 0 {
		headEnd := headEndOffset(headSource, headCap, headLines, headCap == totalBytes && baseOffset == 0, tailTargetAbs)
		startBuf = headSource[:headEnd]
	}

	// Prepare tail slice from buf.
	tailReadAbs := tailTargetAbs - 4
	if tailReadAbs < baseOffset {
		tailReadAbs = baseOffset
	}
	relReadStart := tailReadAbs - baseOffset
	if relReadStart < 0 {
		relReadStart = 0
	}
	if relReadStart > len(buf) {
		relReadStart = len(buf)
	}
	tailBuf := buf[relReadStart:]

	relMinFrom := tailTargetAbs - tailReadAbs
	if relMinFrom < 0 {
		relMinFrom = 0
	}
	from := tailStartOffset(tailBuf, relMinFrom, tailLines)

	// Avoid overlap with startBuf.
	minNonOverlap := len(startBuf) - tailReadAbs
	if from < minNonOverlap {
		if minNonOverlap > len(tailBuf) {
			from = len(tailBuf)
		} else {
			from = minNonOverlap
		}
	}
	endBuf := tailBuf[from:]

	cutBytes := totalBytes - len(startBuf) - len(endBuf)
	if cutBytes <= 0 {
		combined := make([]byte, 0, len(startBuf)+len(endBuf))
		combined = append(combined, startBuf...)
		combined = append(combined, endBuf...)
		return string(combined), false
	}

	endCutsLine := len(endBuf) > 0 && tailReadAbs+from > 0 && from > 0 && tailBuf[from-1] != '\n'
	totalLines := totalNewlines
	if len(buf) > 0 && buf[len(buf)-1] != '\n' {
		totalLines++
	}
	note := middleCutNote(startBuf, endBuf, endCutsLine, cutBytes, totalLines, true)

	parts := make([]string, 0, 3)
	for _, s := range []string{string(startBuf), note, string(endBuf)} {
		if s == "" {
			continue
		}
		s = strings.TrimSuffix(s, "\n")
		s = strings.TrimSuffix(s, "\r")
		parts = append(parts, s)
	}
	return strings.Join(parts, "\n\n"), true
}

type tailRangeResult struct {
	text         string
	nextOffset   int
	skippedStart int
	skippedEnd   int
	skippedBytes int
	evicted      bool
	truncated    bool
}

// readTailRange reads unread bytes from logical offset start..totalBytes.
// When the unread slice fits within maxBytes/maxLines, it returns all of it.
// Otherwise it returns the latest bounded tail, advancing nextOffset to totalBytes.
func readTailRange(buf []byte, baseOffset, totalBytes, start, maxBytes, maxLines int) tailRangeResult {
	if start < 0 {
		start = 0
	}
	if start >= totalBytes {
		return tailRangeResult{
			nextOffset:   start,
			skippedStart: start,
			skippedEnd:   start,
		}
	}

	evicted := false
	effectiveStart := start
	if effectiveStart < baseOffset {
		effectiveStart = baseOffset
		evicted = true
	}

	avail := buf[effectiveStart-baseOffset:]
	if !evicted && len(avail) <= maxBytes {
		nl := bytes.Count(avail, []byte{'\n'})
		lineCount := nl
		if len(avail) > 0 && avail[len(avail)-1] != '\n' {
			lineCount++
		}
		if lineCount <= maxLines {
			return tailRangeResult{
				text:         string(avail),
				nextOffset:   totalBytes,
				skippedStart: start,
				skippedEnd:   start,
			}
		}
	}

	targetAbs := totalBytes - maxBytes
	if targetAbs < effectiveStart {
		targetAbs = effectiveStart
	}
	readAbs := targetAbs - 4
	if readAbs < effectiveStart {
		readAbs = effectiveStart
	}
	relReadStart := readAbs - baseOffset
	sliceBuf := buf[relReadStart:]
	from := tailStartOffset(sliceBuf, targetAbs-readAbs, maxLines)
	out := sliceBuf[from:]
	absTailStart := readAbs + from
	skippedBytes := absTailStart - start
	if skippedBytes < 0 {
		skippedBytes = 0
	}
	return tailRangeResult{
		text:         string(out),
		nextOffset:   totalBytes,
		skippedStart: start,
		skippedEnd:   absTailStart,
		skippedBytes: skippedBytes,
		evicted:      evicted,
		truncated:    skippedBytes > 0,
	}
}

// readChunkFromBytes reads forward sequentially from an explicit logical offset.
func readChunkFromBytes(buf []byte, baseOffset, totalBytes, offset, maxBytes, maxLines int) (text string, nextOffset int, skippedStart, skippedEnd, skippedBytes int, evicted bool) {
	if offset < 0 {
		offset = 0
	}
	if offset >= totalBytes || totalBytes == 0 {
		return "", offset, offset, offset, 0, false
	}

	effectiveOffset := offset
	if effectiveOffset < baseOffset {
		skippedStart = offset
		skippedEnd = baseOffset
		skippedBytes = baseOffset - offset
		effectiveOffset = baseOffset
		evicted = true
	}

	relOffset := effectiveOffset - baseOffset
	avail := buf[relOffset:]
	take := len(avail)
	if take > maxBytes {
		take = maxBytes
	}
	slice := avail[:take]
	// Avoid splitting a multi-byte UTF-8 rune at the end boundary (up to 4 bytes).
	for i := 0; i < 4 && len(slice) > 0 && !utf8.Valid(slice); i++ {
		slice = slice[:len(slice)-1]
	}
	text = string(slice)
	if maxLines > 0 {
		lines := 0
		for i := 0; i < len(text); i++ {
			if text[i] == '\n' {
				lines++
				if lines >= maxLines {
					text = text[:i+1]
					break
				}
			}
		}
	}
	advance := len(text)
	if advance == 0 && take > 0 {
		advance = 1
	}
	if advance > take {
		advance = take
	}
	return text, effectiveOffset + advance, skippedStart, skippedEnd, skippedBytes, evicted
}

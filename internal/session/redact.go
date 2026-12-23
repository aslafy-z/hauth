package session

import (
	"bytes"
	"regexp"
)

const redactedMark = "[REDACTED]"

// secretRes match credential shapes we know can appear in login output.
// sk-ant- is listed before the generic sk- pattern only for clarity; both
// replace with the same marker.
var secretRes = []*regexp.Regexp{
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`glpat-[A-Za-z0-9_.-]{20,}`),
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{10,}`),
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._+/=-]{8,}`),
}

// Redact replaces recognized secrets in p. Safe on arbitrary byte streams.
func Redact(p []byte) []byte {
	for _, re := range secretRes {
		p = re.ReplaceAll(p, []byte(redactedMark))
	}
	return p
}

// secretMarkers are the prefixes that can start a secret. A stream chunk
// ending in the middle of one must be held back until enough bytes arrive
// to decide, otherwise a token split across two reads escapes redaction.
var secretMarkers = [][]byte{
	[]byte("ghp_"), []byte("gho_"), []byte("ghu_"), []byte("ghs_"), []byte("ghr_"),
	[]byte("github_pat_"), []byte("glpat-"),
	[]byte("sk-"), []byte("eyJ"), []byte("Bearer "), []byte("bearer "),
}

const holdCap = 8192

func isTokenByte(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	case b == '_' || b == '-' || b == '.' || b == '+' || b == '/' || b == '=':
		return true
	}
	return false
}

// holdStart returns the index from which b must be withheld because its
// suffix could be the beginning of a secret (a marker followed only by
// token bytes, or a partial marker cut by the chunk boundary), or -1. The
// earliest such index counts: a token may contain what looks like the start of
// another one.
func holdStart(b []byte) int {
	run := len(b) // where the token bytes that end b begin
	for run > 0 && isTokenByte(b[run-1]) {
		run--
	}
	first := len(b)
	for _, m := range secretMarkers {
		from := max(0, run-len(m))
		if i := bytes.Index(b[from:], m); i >= 0 {
			first = min(first, from+i)
		}
		for k := min(len(m)-1, len(b)); k >= 1; k-- {
			if bytes.HasSuffix(b, m[:k]) {
				first = min(first, len(b)-k)
				break
			}
		}
	}
	if first == len(b) || len(b)-first >= holdCap {
		return -1 // nothing to hold, or an unreasonably long run
	}
	return first
}

// StreamRedactor redacts a byte stream incrementally, holding back a tail
// that could be the start of a secret until the next Write, Release or Flush.
type StreamRedactor struct {
	held  []byte
	shown int // how much of held was already emitted by Release
}

func NewStreamRedactor() *StreamRedactor { return &StreamRedactor{} }

// Write returns the redacted bytes that are safe to emit now.
func (r *StreamRedactor) Write(p []byte) []byte {
	combined := append(r.held, p...)
	start := holdStart(combined)
	if start < 0 {
		start = len(combined)
	}
	out := r.emit(combined[:start])
	r.held = append([]byte(nil), combined[start:]...)
	r.shown = max(0, r.shown-start)
	return out
}

// Release emits what is held although more may follow, for output that
// pauses: what someone types is echoed one key at a time. It stays known, so
// that a secret it turns out to begin is cut there.
func (r *StreamRedactor) Release() []byte {
	if secretAt(r.held) != nil {
		return nil
	}
	out := append([]byte(nil), r.held[r.shown:]...)
	r.shown = len(r.held)
	return out
}

// Flush emits whatever is still held, redacted.
func (r *StreamRedactor) Flush() []byte {
	out := r.emit(r.held)
	r.held, r.shown = nil, 0
	return out
}

// emit redacts b, whose first bytes may be on screen already.
func (r *StreamRedactor) emit(b []byte) []byte {
	shown := min(r.shown, len(b))
	if loc := secretAt(b); loc != nil && loc[0] < shown {
		return append([]byte(redactedMark), Redact(b[loc[1]:])...)
	}
	return Redact(b[shown:])
}

// secretAt locates the first secret in b.
func secretAt(b []byte) []int {
	var first []int
	for _, re := range secretRes {
		if loc := re.FindIndex(b); loc != nil && (first == nil || loc[0] < first[0]) {
			first = loc
		}
	}
	return first
}

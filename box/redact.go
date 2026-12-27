package box

import (
	"bytes"
	"io"
)

// redact.go — replaces secrets with **** in output returned to the caller.
// Services commonly print their environment to stdout at startup, and an AI often prints only part of a config file
// (cut, fold, head -c, sort, tr).
// Only what is returned is masked: log files of background commands stay as written. Which values are masked, and which
// parts of a value are random, is in redact_values.go.
//
// There is one way to recognize a secret: from each position in the output, read along the secret character by character
// and see which stretch of it is there. A stretch that is long enough becomes ****:
//   - 48 bits of random characters (8 characters of base64, 12 of hex; 10 when the letter case was changed), wherever in
//     the key it starts or breaks off;
//   - or one whole line, exactly: a password that looks like a word has nothing random to count.
//
// Whitespace, line breaks and escapes are skipped while reading (the two characters \n are a line break), and random
// characters match in either case: folded, indented, single-line JSON and multi-line PEM all read the same.

const (
	maskText   = "****"
	maskBits   = 48  // this many random bits identify the key. Unrelated output rarely matches: about 6 in a million per MB of base64 for a 1700-character key
	foldedBits = 58  // this many when the letter case differs from the secret: a character then says only 5 bits, so it takes a few more to be as sure
	seedLen    = 4   // find candidate positions by 4 characters, then read on from there
	maxGap     = 256 // two characters still count as consecutive with up to this much whitespace between them
	resumeBits = 24  // enough to pick up again right after a masked stretch broke off for a few characters
	resumeGap  = 40  // how many characters of output may come before it picks up (a line number, a prefix)
	resumeSkip = 8   // how many characters of the secret may be missing there (replaced or deleted by tr)
	foldPiece  = 4   // a folded line has at least this many characters; one per line (seq 1 8) is not folding
)

// mark describes each character of text.
const (
	markStart = 1 << iota // a line starts with this character
	markEnd               // a line ends with this character
	markGap               // whitespace or a line break comes before it
	markSpace             // whitespace without a line break comes before it
)

// masker holds the values to mask in one output. A nil masker does nothing.
type masker struct {
	text    []byte  // every value without whitespace and escapes, joined; a 0 comes first and after each value
	mark    []uint8 // as long as text
	bits    []int32 // bits[i] is how many random bits text[:i] holds
	head    []int32 // hash of 4 characters → a position in text that starts with them, 0 for none
	prev    []int32 // the next candidate with the same hash
	shift   uint
	longest int // bytes in the longest value
}

// plainByte is a character as compared: letters in lower case; whitespace, single quotes and backslashes are 0 (nextChar handles them).
var plainByte = func() (t [256]byte) {
	for i := range t {
		t[i] = byte(i)
		if i >= 'A' && i <= 'Z' {
			t[i] += 'a' - 'A'
		}
	}
	for _, c := range " \t\n\r\v\f'\\" {
		t[c] = 0
	}
	return t
}()

// nextChar returns where the next character to compare in b[i:] is, or len(b) when there is none.
// A backslash followed by n, r or t is whitespace and both are skipped; before anything else only the backslash is.
// Single quotes are always skipped, which also undoes how a shell escapes them.
func nextChar(b []byte, i int) int {
	for i < len(b) && plainByte[b[i]] == 0 {
		if b[i] == '\\' {
			if i+1 == len(b) {
				return len(b)
			}
			if c := b[i+1]; c == 'n' || c == 'r' || c == 't' {
				i++
			}
		}
		i++
	}
	return i
}

func newMasker(values []maskValue) *masker {
	m := load(withParts(values)...)
	if len(m.text) == 1 {
		return nil
	}
	m.index()
	return m
}

// load joins the values and works out which characters are random; it cannot search yet.
func load(values ...maskValue) *masker {
	m := &masker{text: []byte{0}, mark: []uint8{0}, bits: []int32{0, 0}}
	for _, v := range values {
		m.add(v)
	}
	return m
}

func (m *masker) add(v maskValue) {
	from := len(m.text)
	for _, line := range bytes.Split([]byte(v.text), []byte("\n")) {
		begin, gap := len(m.text), uint8(markGap)
		for i := 0; ; {
			j := nextChar(line, i)
			if j == len(line) {
				break
			}
			m.text = append(m.text, line[j])
			m.mark = append(m.mark, gap|gapMark(line[i:j]))
			gap, i = 0, j+1
		}
		if !v.part && len(m.text)-begin >= seedLen && longEnough(line) {
			m.mark[begin] |= markStart
			m.mark[len(m.text)-1] |= markEnd
		}
	}
	if len(m.text) == from {
		return
	}
	sum := m.bits[from]
	for _, w := range randomBits(m.text[from:], m.mark[from:], v.secret) {
		sum += int32(w)
		m.bits = append(m.bits, sum)
	}
	m.text, m.mark, m.bits = append(m.text, 0), append(m.mark, 0), append(m.bits, sum)
	m.longest = max(m.longest, len(v.text))
}

// gapMark says what was skipped between two characters.
func gapMark(skipped []byte) uint8 {
	var mark uint8
	for i, c := range skipped {
		switch {
		case c == '\r' || c == '\n', (c == 'n' || c == 'r') && skipped[i-1] == '\\':
			return markGap
		case c != '\\':
			mark = markGap | markSpace
		}
	}
	return mark
}

const seedHash = 2654435761

// index records where reading can start: at every random character and at the start of every line. The table is kept
// sparse so that unrelated output passes with one lookup.
func (m *masker) index() {
	size := 1 << 10
	for m.shift = 22; size < 4*len(m.text); m.shift-- {
		size <<= 1
	}
	m.head = make([]int32, size)
	m.prev = make([]int32, len(m.text))
	for p := 1; p+seedLen < len(m.text); p++ {
		if m.mark[p]&markStart == 0 && m.bits[p+1] == m.bits[p] {
			continue
		}
		var seed uint32
		for _, c := range m.text[p : p+seedLen] {
			if c == 0 {
				seed = 0
				break
			}
			seed = seed<<8 | uint32(plainByte[c])
		}
		if seed == 0 {
			continue
		}
		h := seed * seedHash >> m.shift
		m.prev[p], m.head[h] = m.head[h], int32(p)
	}
}

func (m *masker) empty() bool { return m == nil }

type span struct{ start, end int }

// maskState carries over from one chunk of an output to the next.
type maskState struct {
	pos   int  // where in text the secret goes on after the stretch just masked
	left  int  // how many more characters to look for it, 0 for nothing to pick up
	glued bool // the last thing written is ****
}

// find returns what to mask in b. used is how much of b is settled: unless final, whatever depends on what comes next is
// left for the next call.
func (m *masker) find(b []byte, final bool, st *maskState) (spans []span, used int) {
	var at [seedLen]int // where the last 4 characters are in b
	var seed uint32
	n := 0
	for i := 0; i < len(b); {
		c := plainByte[b[i]]
		if c == 0 {
			i = nextChar(b, i)
			if n > 0 && i-at[(n-1)%seedLen] > maxGap {
				n = 0
			}
			continue
		}
		at[n%seedLen] = i
		seed = seed<<8 | uint32(c)
		n++
		i++
		if n < seedLen {
			continue
		}
		first := m.head[seed*seedHash>>m.shift]
		if first == 0 && st.left == 0 {
			continue
		}
		s, wait := m.match(b, at[n%seedLen], first, final, st)
		if wait {
			return spans, s.start
		}
		if s.end > 0 {
			spans = append(spans, s)
			i, n = s.end, 0
		}
	}
	// Fewer than 4 characters follow the last 3, so they have not been tried as a start yet.
	for k := max(n-seedLen+1, 0); k < n; k++ {
		start := at[k%seedLen]
		if !final {
			return spans, start
		}
		if s, _ := m.match(b, start, 0, true, st); s.end > 0 {
			spans = append(spans, s)
			break
		}
	}
	if !final && len(b) > 0 && b[len(b)-1] == '\\' {
		return spans, len(b) - 1
	}
	return spans, len(b)
}

// match reads on from b[start] at every candidate position and returns how far to mask (end is 0 when it is not a secret).
// wait means b ran out while still matching: it depends on what comes next.
func (m *masker) match(b []byte, start int, first int32, final bool, st *maskState) (best span, wait bool) {
	best.start = start
	pos := 0
	for p := int(first); p != 0; p = int(m.prev[p]) {
		r := m.read(b, start, p)
		if r.open && !final {
			return best, true
		}
		end, next := r.end, r.pos
		if m.bits[r.same]-m.bits[p] < maskBits && m.bits[r.pos]-m.bits[p] < foldedBits {
			if m.mark[p]&markStart == 0 {
				continue
			}
			end, next = r.line, 0
		}
		if end > best.end {
			best.end, pos = end, next
		}
	}
	if st.left > 0 {
		for p := st.pos; p <= st.pos+resumeSkip && m.text[p] != 0; p++ {
			r := m.read(b, start, p)
			if r.open && !final {
				return best, true
			}
			if r.end > best.end && m.bits[r.pos]-m.bits[p] >= resumeBits {
				best.end, pos = r.end, r.pos
			}
		}
		st.left--
	}
	if best.end > 0 {
		st.pos, st.left = pos, 0
		if m.text[pos] != 0 {
			st.left = resumeGap
		}
	}
	return best, false
}

// reading is a stretch that matches from some position on.
type reading struct {
	end, pos int  // after the last matching character: where in b, where in text
	same     int  // how far in text the letter case is the same as in the secret
	line     int  // where in b the last line that was read whole and exactly ends; 0 for none
	open     bool // b ran out, still matching
}

// read compares character by character from b[i] and text[p] and stops at the first that differs.
// Another case or other whitespace does not stop it, but the line then no longer counts as exact.
func (m *masker) read(b []byte, i, p int) reading {
	r := reading{end: i, pos: p, same: p}
	exact, piece := true, foldPiece
	for m.text[r.pos] != 0 {
		j := nextChar(b, r.end)
		if j-r.end > maxGap {
			break
		}
		if j == len(b) {
			r.open = true
			break
		}
		want := m.text[r.pos]
		if plainByte[b[j]] != plainByte[want] {
			break
		}
		if exact && r.pos > p {
			gap := uint8(0)
			if j > r.end {
				gap = gapMark(b[r.end:j])
			}
			switch {
			case (gap != 0) == (m.mark[r.pos]&markGap != 0):
				piece++
			case gap == markGap && piece >= foldPiece:
				piece = 1
			default:
				exact = false
			}
		}
		exact = exact && b[j] == want
		if exact && m.mark[r.pos]&markEnd != 0 {
			r.line = j + 1
		}
		if b[j] == want && r.same == r.pos {
			r.same++
		}
		r.end, r.pos = j+1, r.pos+1
	}
	return r
}

// render returns b[from:to] masked. glued means the output so far ends in ****: a stretch right after it does not get another.
func render(b []byte, spans []span, from, to int, glued bool) []byte {
	if len(spans) == 0 {
		return b[from:to]
	}
	var out []byte
	for _, s := range spans {
		if s.end <= from {
			continue
		}
		s.start = max(s.start, from)
		out = append(out, b[from:s.start]...)
		out = appendMask(out, b[s.start:s.end], glued && s.start == from)
		from, glued = s.end, true
	}
	return append(out, b[from:to]...)
}

// appendMask writes a stretch of a secret as ****: one per line when it was printed over several, keeping line breaks and indentation.
func appendMask(out, secret []byte, glued bool) []byte {
	for _, line := range bytes.SplitAfter(secret, []byte("\n")) {
		body := bytes.TrimSpace(line)
		if len(body) == 0 {
			out = append(out, line...)
			continue
		}
		lead := bytes.Index(line, body)
		out = append(out, line[:lead]...)
		if !glued {
			out = append(out, maskText...)
		}
		glued = false
		out = append(out, line[lead+len(body):]...)
	}
	return out
}

func (m *masker) mask(b []byte) []byte {
	if m.empty() {
		return b
	}
	spans, _ := m.find(b, true, &maskState{})
	return render(b, spans, 0, len(b), false)
}

func (m *masker) maskString(s string) string {
	if m.empty() {
		return s
	}
	return string(m.mask([]byte(s)))
}

// before is how many extra bytes to read ahead of a tail cut from the middle: its first character may be inside a value,
// which has to be read from its start.
// A value may be printed longer than it is (folded, escaped), so allow twice its length.
func (m *masker) before() int {
	if m.empty() {
		return 0
	}
	return 2 * m.longest
}

// tail masks a tail cut from the middle of a file or stream and returns the last n bytes.
// With fromStart=false the first before() bytes of raw are leading context, used to recognize values and not returned.
func (m *masker) tail(raw []byte, fromStart bool, n int) []byte {
	out := raw
	if !m.empty() {
		from := 0
		if !fromStart {
			from = min(m.before(), len(raw))
		}
		spans, _ := m.find(raw, true, &maskState{})
		out = render(raw, spans, from, len(raw), false)
	}
	if n > 0 && len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// maskWriter masks one output stream: a secret may be split across two Writes, so whatever is not settled is held for the
// next chunk, and Flush masks and writes the rest at the end. One per stream; not safe for concurrent writes.
type maskWriter struct {
	m       *masker
	w       io.Writer
	pending []byte
	state   maskState
}

func (mw *maskWriter) Write(p []byte) (int, error) {
	mw.pending = append(mw.pending, p...)
	if err := mw.emit(false); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (mw *maskWriter) Flush() { _ = mw.emit(true) }

func (mw *maskWriter) emit(final bool) error {
	spans, used := mw.m.find(mw.pending, final, &mw.state)
	if used == 0 {
		return nil
	}
	_, err := mw.w.Write(render(mw.pending, spans, 0, used, mw.state.glued))
	mw.state.glued = len(spans) > 0 && spans[len(spans)-1].end == used
	mw.pending = append(mw.pending[:0], mw.pending[used:]...)
	return err
}

// maskStream wraps an output: with no values to mask it returns w unchanged and flush does nothing.
func maskStream(m *masker, w io.Writer) (io.Writer, func()) {
	if m.empty() {
		return w, func() {}
	}
	mw := &maskWriter{m: m, w: w}
	return mw, mw.Flush
}

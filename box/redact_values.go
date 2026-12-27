package box

import (
	"bytes"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// redact_values.go — which values to mask, and which parts of a value are random. How they are recognized in output and
// replaced with **** is in redact.go.
//
// Values masked: injected secrets (sandbox_start/sandbox_secrets) plus the values in the environment config /work/.sbx/env.
// Config entries whose name marks an address or mode (..._HOST, ..._PORT, ..._REGION, NODE_ENV...) are not masked: they
// are needed for debugging, and masking them would turn localhost, production or ap-northeast-1 into **** throughout
// the output. Names containing KEY, SECRET, TOKEN and the like are always masked.

// maskValue is one value to mask.
type maskValue struct {
	text string
	// secret: its name says it is one (or the user injected it). Only then is a run of hex a key, because commits, images
	// and resource ids look the same: one of those in the config would
	// ruin the output of git log and docker.
	secret bool
	// part: taken from another value and not necessarily telling on its own (postgres as a password), so only its random
	// characters count.
	part bool
}

var secretWords = []string{"SECRET", "TOKEN", "PASSWORD", "PASSWD", "PWD", "KEY", "CREDENTIAL", "AUTH", "PRIVATE", "SIGNATURE", "SALT", "COOKIE", "SESSION", "DSN"}

func secretName(name string) bool { return containsAny(strings.ToUpper(name), secretWords) }

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// settingNameVisible reports whether the value of this environment config name is clearly an address, port or mode,
// which debugging needs to see, so it is not masked.
// Names containing KEY, SECRET, TOKEN, PASSWORD and the like are always masked, even if they also end in _HOST.
func settingNameVisible(name string) bool {
	if secretName(name) {
		return false
	}
	n := strings.ToUpper(name)
	switch n {
	case "HOST", "HOSTNAME", "PORT", "ENV", "TZ", "LANG", "STAGE":
		return true
	}
	for _, s := range []string{"_HOST", "_HOSTNAME", "_PORT", "_REGION", "_ENV", "_ENVIRONMENT", "_STAGE", "_MODE", "_LEVEL", "_PATH", "_DIR", "_NAME", "_TIMEZONE", "_LOCALE"} {
		if strings.HasSuffix(n, s) {
			return true
		}
	}
	return false
}

// longEnough: under 8 characters is not masked; short values (true, 3000, dev) are everywhere and masking them would wreck the output.
func longEnough(line []byte) bool { return utf8.RuneCount(bytes.TrimSpace(line)) >= 8 }

// withParts drops duplicates and adds what is inside a value and gets printed on its own: the password of a connection
// string (cut -d@ -f1),
// JSON fields whose name says they are secret (jq -r .password), and a base64 value decoded (base64 -d).
func withParts(values []maskValue) []maskValue {
	seen := map[maskValue]bool{}
	var out []maskValue
	var add func(v maskValue)
	add = func(v maskValue) {
		if seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
		if v.part {
			return
		}
		if u, err := url.Parse(v.text); err == nil && u.User != nil {
			pw, ok := u.User.Password()
			if !ok {
				pw = u.User.Username()
			}
			add(maskValue{text: pw, secret: true, part: !distinctive(pw)})
		}
		if raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(v.text, "= \t\r\n")); err == nil && len(raw) >= 16 && isText(raw) {
			add(maskValue{text: string(raw), secret: v.secret})
		}
		if t := strings.TrimSpace(v.text); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
			var x any
			if json.Unmarshal([]byte(t), &x) == nil {
				walkJSON("", x, func(name, s string) {
					if secretName(name) {
						add(maskValue{text: s, secret: true, part: !distinctive(s) || !containsAny(strings.ToUpper(name), []string{"PASS", "PWD", "SECRET"})})
					}
				})
			}
		}
	}
	for _, v := range values {
		add(v)
	}
	return out
}

func walkJSON(name string, x any, visit func(name, s string)) {
	switch x := x.(type) {
	case string:
		visit(name, x)
	case []any:
		for _, e := range x {
			walkJSON(name, e, visit)
		}
	case map[string]any:
		for k, e := range x {
			walkJSON(k, e, visit)
		}
	}
}

// distinctive: it has a digit next to a letter, or punctuation. On its own, a password that is just a word (postgres) looks like any other word.
func distinctive(s string) bool {
	if strings.Contains(s, "://") || strings.HasPrefix(s, "/") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte("!#$%^&*+=?~", s[i]) >= 0 || (i > 0 && isDigit(s[i]) != isDigit(s[i-1]) && isAlnum(s[i]) && isAlnum(s[i-1])) {
			return true
		}
	}
	return false
}

// ---- which part is random ----

func isDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isLetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
func isAlnum(c byte) bool  { return isDigit(c) || isLetter(c) }

// commonAfter[a] is the letters that often follow a in English words and in names in code (the 260 most common pairs in
// some 20,000 words, nine in ten of all pairs); bit 0 is a.
var commonAfter = func() (set [26]uint32) {
	for a, after := range []string{
		"bcdfgiklmnprstuvy", "aceilorsu", "acdeghiklmorstu", "acdefilorsu", "abcdefgilmnopqrstvwxy", "acdefilorstu", "aehilnorsu", "aeiort", "abcdefglmnoprstvz",
		"", "eis", "adeilostuy", "abeimopsu", "acdefgiklnostuv", "abcdfgilmnoprstuvw", "acehiloprstu", "u", "acdegiklmnoprstuy", "acdehilmopstuwy",
		"acefhilmoprstuy", "abcefilmnprst", "aei", "aei", "cept", "nps", "e",
	} {
		for _, b := range after {
			set[a] |= 1 << (b - 'a')
		}
	}
	return set
}()

// pairScore says how random two adjacent characters look. Pairs common in words cost points; rare pairs and a letter next
// to a digit earn them.
// Punctuation depends on where it is: in URLs, JSON and sentences it separates words and costs a lot; in opaque, a
// password in one piece, it is part of the randomness.
func pairScore(a, b byte, mark uint8, opaque bool) int {
	switch {
	case mark&markSpace != 0:
		return -10
	case mark&markGap != 0:
		return 0
	case isLetter(a) && isLetter(b):
		score := 5
		if commonAfter[a|0x20-'a']>>(b|0x20-'a')&1 != 0 {
			score = -2
		}
		if (a^b)&0x20 != 0 {
			score += caseSwitch
		}
		return score
	case isDigit(a) && isDigit(b):
		return 0
	case isAlnum(a) && isAlnum(b):
		return 5
	}
	return min(punctScore(a, opaque), punctScore(b, opaque))
}

func punctScore(c byte, opaque bool) int {
	switch c {
	case '/', '-', '_', '=':
		return -2
	}
	switch {
	case c >= 0x80:
		return -10
	case isAlnum(c), opaque:
		return 3
	}
	switch c {
	case '+', '!', '#', '$', '%', '^', '&', '*', '~', '|', '<', '>', '?':
		return 0
	case '.':
		return -5
	}
	return -10
}

const (
	randomScore = 30 // a stretch is random from this score on, about 10 characters
	opaqueScore = 20 // a bit less is enough for a value in one piece whose name says it is secret
	randomDrop  = 20 // a stretch ends at its highest score once it falls this far below it; the higher the score the more it may fall, up to maxDrop
	maxDrop     = 60
	caseSwitch  = 3  // two letters in different cases: half of a random string is, a name only where each word starts
	randomEdge  = 7  // 7 characters are under 48 bits: words swept in at the edge are not taken for the key when printed alone
	hexRun      = 16 // this many hex characters in a row are a run of hex, not base64 that happens to look like it
)

// randomBits returns how many random bits each character of text counts for; what reads like words, names or URLs is 0.
//
// Pair scores are summed along the text and a stretch that gets high enough is random. Measured averages per pair:
// code -3, names -1, random hex +2, random lower case with digits +3, random mixed case +4.
func randomBits(text []byte, mark []uint8, secret bool) []uint8 {
	bits := make([]uint8, len(text))
	opaque, enough := secret && isOpaque(text, mark), randomScore
	if opaque {
		enough = opaqueScore
	}
	start, sum, best, end := 0, 0, 0, 0
	for i := 1; i <= len(text); i++ {
		if i < len(text) {
			sum += pairScore(text[i-1], text[i], mark[i], opaque)
			if sum > best {
				best, end = sum, i
			}
			if sum > 0 && best-sum < min(randomDrop+best/8, maxDrop) {
				continue
			}
		}
		if best >= enough {
			from, to := widen(text, mark, start, end+1, opaque)
			paintRandom(bits[from:to], text[from:to], secret)
			i = to
		}
		start, sum, best = i, 0, 0
	}
	clearPublic(bits, text, mark, secret)
	return bits
}

// widen extends a random stretch to both ends of its string: last characters that happen to look like a word are part of the key too.
// Adjoining characters are taken in when there are at most half as many as random ones (as many, for a value in one piece
// whose name says it is secret). Going back it stops at - or _, which end a prefix (sk_live_, github_pat_), unless the case is mixed.
// Prefixes and what comes after / + = may be other words in a URL, so only under 8 characters of them count; for
// something as long as a private key, a proportion of its length.
func widen(text []byte, mark []uint8, from, to int, opaque bool) (int, int) {
	word := func(c byte) bool { return opaque || isAlnum(c) || c == '-' || c == '_' }
	noPrefix := func(c byte) bool { return word(c) && c != '-' && c != '_' }
	token := func(c byte) bool { return word(c) || c == '/' || c == '+' || c == '=' }
	most, edge := (to-from)/2, max(randomEdge, (to-from)/16)
	if opaque {
		most = to - from
	}
	to += reach(text, mark, to, 1, most, word)
	to += reach(text, mark, to, 1, edge, token)
	n := reach(text, mark, from-1, -1, most, word)
	if before := text[from-n : from]; !hasByte(before, 'a', 'z') || !hasByte(before, 'A', 'Z') {
		n = reach(text, mark, from-1, -1, most, noPrefix)
	}
	from -= n
	from -= reach(text, mark, from-1, -1, edge, token)
	return from, to
}

// reach walks over adjoining characters from text[i] in the direction of step and returns how many; more than most means it is something else, 0.
// The PEM markers (-----END) are not part of the key: it stops there.
func reach(text []byte, mark []uint8, i, step, most int, ok func(byte) bool) int {
	n, gap := 0, i
	if step < 0 {
		gap = i + 1
	}
	for ; i >= 0 && i < len(text) && ok(text[i]) && mark[gap]&markSpace == 0; i, gap = i+step, gap+step {
		if text[i] == '-' && bytes.Contains(text[max(i-4, 0):min(i+5, len(text))], []byte("-----")) {
			break
		}
		if n++; n > most {
			return 0
		}
	}
	return n
}

// isOpaque: in one piece with no whitespace inside, neither a URL nor JSON.
func isOpaque(text []byte, mark []uint8) bool {
	for _, k := range mark {
		if k&markSpace != 0 {
			return false
		}
	}
	return !bytes.Contains(text, []byte("://")) && text[0] != '{' && text[0] != '['
}

// paintRandom gives every character of a random stretch its bits: 6 with both cases, 5 with one, 4 for hex (0 when the name does not say it is secret).
func paintRandom(bits []uint8, text []byte, secret bool) {
	each, hex := uint8(5), uint8(0)
	if hasByte(text, 'A', 'Z') && hasByte(text, 'a', 'z') {
		each = 6
	}
	if secret {
		hex = 4
	}
	for i := 0; i < len(text); {
		end := i + max(hexPrefix(text[i:], 'a'), hexPrefix(text[i:], 'A'))
		b := hex
		if end-i < min(hexRun, len(text)) {
			b, end = each, i+1
		}
		for ; i < end; i++ {
			// A repeated character does not count: keys and images in base64 both have long runs of A.
			if i < 2 || text[i] != text[i-1] || text[i] != text[i-2] {
				bits[i] = b
			}
		}
	}
}

func hasByte(text []byte, from, to byte) bool {
	return bytes.IndexFunc(text, func(r rune) bool { return r >= rune(from) && r <= rune(to) }) >= 0
}

// hexPrefix returns how many characters at the start of text are hex (or the - of a UUID); a is 'a' or 'A', a run has only one case.
func hexPrefix(text []byte, a byte) int {
	i := 0
	for i < len(text) && (isDigit(text[i]) || text[i] == '-' || text[i] >= a && text[i] < a+6) {
		i++
	}
	return i
}

// clearPublic sets parts that look random but anyone can see back to 0.
func clearPublic(bits []uint8, text []byte, mark []uint8, secret bool) {
	// Host names (the ids of RDS, CloudFront): they have dots and the last label is lower-case letters.
	for i := 0; i < len(text); i++ {
		end, dot := i, -1
		for ; end < len(text) && (isAlnum(text[end]) || text[end] == '-' || text[end] == '.'); end++ {
			if text[end] == '.' {
				dot = end
			}
		}
		if dot > i && end-dot > 2 && isLowerWord(text[dot+1:end]) {
			clear(bits[i:end])
		}
		i = end
	}
	// PEM blocks that are not private keys: certificates, public keys.
	for i := 0; ; {
		k := bytes.Index(text[i:], []byte("-----BEGIN"))
		if k < 0 {
			break
		}
		block := text[i+k:]
		if end := bytes.Index(block, []byte("-----END")); end >= 0 {
			block = block[:end]
		}
		if label, _, _ := bytes.Cut(block[len("-----BEGIN"):], []byte("-----")); !bytes.Contains(label, []byte("PRIVATE")) {
			clear(bits[i+k : i+k+len(block)])
		}
		i += k + len(block)
	}
	// In base64, only the parts that are random inside count.
	for i := 0; i < len(text); i++ {
		if !isAlnum(text[i]) {
			continue
		}
		end := i + 1
		for end < len(text) && mark[end]&markSpace == 0 && isBase64(text[end:]) {
			end++
		}
		if end-i >= 16 {
			raw, _ := base64.RawStdEncoding.DecodeString(base64URL.Replace(string(text[i:end])))
			if parts, ok := randomInside(raw, secret); ok {
				at := i
				for _, p := range parts {
					clear(bits[at:max(at, i+p.start*4/3)])
					at = i + (p.end*4+2)/3
				}
				clear(bits[at:end])
			}
		}
		i = end
	}
}

var base64URL = strings.NewReplacer("-", "+", "_", "/")

// isBase64: the first character of text is still base64. Two - in a row belong to a PEM marker.
func isBase64(text []byte) bool {
	c := text[0]
	return isAlnum(c) || c == '+' || c == '/' || c == '_' || c == '-' && !bytes.HasPrefix(text, []byte("--"))
}

// randomInside returns which parts of decoded base64 are random. With ok false it is not something known and all of it counts.
//   - text (the first two parts of a JWT, JSON wrapped in base64): anyone can decode it and the same words always encode
//     the same, so it is judged as text;
//   - a private key: only its numbers. The rest (types, lengths, algorithm ids) is the same in every key, and in other
//     people's public keys and certificates.
func randomInside(raw []byte, secret bool) (parts []span, ok bool) {
	if !isText(raw) {
		parts = keyNumbers(raw)
		return parts, parts != nil
	}
	m, k := load(maskValue{text: string(raw), secret: secret}), 1
	for i := nextChar(raw, 0); i < len(raw); i = nextChar(raw, i+1) {
		if m.bits[k+1] > m.bits[k] {
			parts = append(parts, span{i, i + 1})
		}
		k++
	}
	return parts, true
}

// keyNumbers returns where in raw the numbers of a private key are (contents of 16 bytes or more), none for an unknown format.
func keyNumbers(raw []byte) []span {
	const openSSH = "openssh-key-v1\x00"
	switch {
	case bytes.HasPrefix(raw, []byte(openSSH)):
		return sshNumbers(raw[len(openSSH):], len(openSSH))
	case len(raw) > 0 && raw[0] == 0x30: // a private key in PEM is one SEQUENCE
		return derNumbers(raw, 0)
	}
	return nil
}

// derNumbers reads DER element by element; at is where der starts.
func derNumbers(der []byte, at int) (numbers []span) {
	for len(der) > 0 {
		var v asn1.RawValue
		rest, err := asn1.Unmarshal(der, &v)
		if err != nil {
			return nil
		}
		end := at + len(v.FullBytes)
		from := end - len(v.Bytes)
		var inner []span
		if v.IsCompound || v.Tag == asn1.TagOctetString {
			inner = derNumbers(v.Bytes, from)
		}
		if inner == nil && !v.IsCompound && len(v.Bytes) >= 16 && !isText(v.Bytes) {
			inner = []span{{from, end}}
		}
		numbers = append(numbers, inner...)
		der, at = rest, end
	}
	return numbers
}

// sshNumbers reads the fields of OpenSSH, each a 4-byte length and its contents, which may again be fields.
func sshNumbers(raw []byte, at int) (numbers []span) {
	for len(raw) >= 4 {
		size := 0
		if n := binary.BigEndian.Uint32(raw); n > 1 && n <= uint32(len(raw)-4) {
			size = int(n) // 1 is how many keys there are and a huge one is a check value: just a number, no contents after it
		}
		body := raw[4 : 4+size]
		if inner := sshNumbers(body, at+4); inner != nil {
			numbers = append(numbers, inner...)
		} else if size >= 16 && !isText(body) {
			numbers = append(numbers, span{at + 4, at + 4 + size})
		}
		raw, at = raw[4+size:], at+4+size
	}
	return numbers
}

func isText(b []byte) bool {
	return utf8.Valid(b) && bytes.IndexFunc(b, func(r rune) bool { return r < ' ' && !unicode.IsSpace(r) || r == 0x7f }) < 0
}

func isLowerWord(s []byte) bool {
	for _, c := range s {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// ---- environment config files ----

// envFileValues reads the values of every service config in dir (/work/.sbx/env), except names that mark an address or mode.
// It reads <service>.sh rather than .env: both hold the same variables (envfiles.go writes them together), but multi-line values (PEM keys) are only in .sh.
func envFileValues(dir string) []maskValue {
	files, _ := filepath.Glob(filepath.Join(dir, "*.sh"))
	var out []maskValue
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for k, v := range parseShellExports(string(b)) {
			if !settingNameVisible(k) {
				out = append(out, maskValue{text: v, secret: secretName(k)})
			}
		}
	}
	return out
}

// parseShellExports parses the .sh written by WriteEnvFiles: one export KEY='VALUE' per line (single quotes escaped as in shellQuote; values may span lines); lines starting with # are comments.
func parseShellExports(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		if rest, ok := strings.CutPrefix(s, "export "); ok {
			if eq := strings.IndexByte(rest, '='); eq > 0 && !strings.ContainsAny(rest[:eq], " \n") {
				if v, used, ok := unquoteSingle(rest[eq+1:]); ok {
					out[rest[:eq]] = v
					s = rest[eq+1+used:]
				}
			}
		}
		nl := strings.IndexByte(s, '\n')
		if nl < 0 {
			break
		}
		s = s[nl+1:]
	}
	return out
}

// unquoteSingle decodes the shellQuote string at the start and returns the value and the number of bytes consumed.
func unquoteSingle(s string) (string, int, bool) {
	var b strings.Builder
	i := 0
	for {
		if i >= len(s) || s[i] != '\'' {
			return "", 0, false
		}
		j := strings.IndexByte(s[i+1:], '\'')
		if j < 0 {
			return "", 0, false
		}
		b.WriteString(s[i+1 : i+1+j])
		i += j + 2
		if strings.HasPrefix(s[i:], `\'`) {
			b.WriteByte('\'')
			i += 2
			continue
		}
		return b.String(), i, true
	}
}

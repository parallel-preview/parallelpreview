package speech

import (
	"embed"
	"strings"
	"sync"
)

// The dictionaries are OpenCC's (https://github.com/BYVoid/OpenCC, Apache-2.0: opencc/LICENSE): Simplified to
// Traditional phrases and characters, then the forms Taiwan writes. One line is "from<tab>to", or several to choose
// from with the usual one first.
//
//go:embed opencc/*.txt
var openCC embed.FS

type dictionary struct {
	words   map[string]string
	longest int // runes of the longest entry
}

func readDictionary(names ...string) dictionary {
	d := dictionary{words: map[string]string{}}
	for _, name := range names {
		raw, err := openCC.ReadFile("opencc/" + name + ".txt")
		if err != nil {
			panic(err) // embedded: a missing file does not build
		}
		for _, line := range strings.Split(string(raw), "\n") {
			from, to, ok := strings.Cut(strings.TrimSpace(line), "\t")
			if !ok {
				continue
			}
			to, _, _ = strings.Cut(to, " ")
			d.words[from] = to
			d.longest = max(d.longest, len([]rune(from)))
		}
	}
	return d
}

// convert replaces the longest entry found at each place, left to right.
func (d dictionary) convert(text string) string {
	var out strings.Builder
	runes := []rune(text)
next:
	for i := 0; i < len(runes); {
		for n := min(d.longest, len(runes)-i); n > 0; n-- {
			if to, ok := d.words[string(runes[i:i+n])]; ok {
				out.WriteString(to)
				i += n
				continue next
			}
		}
		out.WriteRune(runes[i])
		i++
	}
	return out.String()
}

var dictionaries = sync.OnceValue(func() [2]dictionary {
	return [2]dictionary{readDictionary("STPhrases", "STCharacters"), readDictionary("TWVariants")}
})

// traditional writes Chinese in Traditional characters as used in Taiwan. A transcription model asked for them still
// answers in Simplified now and then, for a whole sentence at a time. Words stay as they were said: only the
// characters change.
func traditional(text string) string {
	for _, d := range dictionaries() {
		text = d.convert(text)
	}
	return text
}

package lang

import (
	"slices"

	"golang.org/x/text/language"
)

// maxSpoken is how many languages Spoken returns: a speech model does best with the likely ones only.
const maxSpoken = 3

// speech are the languages OpenAI's transcription models take as a hint besides Chinese. They refuse a request that
// names any other.
var speech = []string{
	"af", "ar", "az", "be", "bg", "bn", "bs", "ca", "cs", "cy", "da", "de", "el", "en", "es", "et", "fa", "fi", "fil",
	"fr", "gl", "gu", "he", "hi", "hr", "hu", "hy", "id", "is", "it", "ja", "ka", "kk", "kn", "ko", "lt", "lv", "mi",
	"mk", "ml", "mr", "ms", "nb", "ne", "nl", "no", "pl", "pt", "ro", "ru", "sk", "sl", "sr", "sv", "sw", "ta",
	"te", "th", "tl", "tr", "uk", "ur", "vi", "yue",
}

// Spoken is what someone may be speaking, likeliest first, from their browser's Accept-Language: the languages it
// lists, then the main language of the region its first one names (en-BD is English set by someone in Bangladesh).
// Languages are ISO 639 codes, any Chinese is zh-Hant, and one that speech models do not take is left out.
func Spoken(acceptLanguage string) []string {
	tags, _, err := language.ParseAcceptLanguage(acceptLanguage)
	if err != nil || len(tags) == 0 {
		return nil
	}
	if region, sure := tags[0].Region(); sure == language.Exact {
		if local, err := language.Compose(region); err == nil {
			tags = append(tags, local)
		}
	}
	var out []string
	for _, tag := range tags {
		base, _ := tag.Base()
		l := base.String()
		if l == "zh" {
			l = ZhHant
		} else if !slices.Contains(speech, l) {
			continue
		}
		if len(out) < maxSpoken && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

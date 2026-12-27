// Package lang is the list of languages the server and its AIs write in: account language, notifications, the text
// AIs get over MCP, draft pictures, speech to text and what a tester writes all pick from this one list.
//
// A language is added here and in every table that holds one text per language (each package's tests check that
// every language is there).
package lang

import "strings"

const (
	ZhHant = "zh-Hant"
	En     = "en"
	Ja     = "ja"
	Ko     = "ko"
	Vi     = "vi"
)

// Supported are the languages an account can choose, in the order of the app's language menu.
var Supported = []string{ZhHant, En, Ja, Ko, Vi}

// Normalize turns a locale from an app, browser or host (zh-Hant, zh-TW, ja-JP, ko_KR, en-US, or an Accept-Language
// such as "vi-VN,vi;q=0.9") into one of Supported; "" when it is none of them. Any Chinese is zh-Hant.
func Normalize(tag string) string {
	primary, _, _ := strings.Cut(strings.TrimSpace(tag), ",")
	primary, _, _ = strings.Cut(primary, ";")
	primary = strings.ReplaceAll(primary, "_", "-")
	primary, _, _ = strings.Cut(primary, "-")
	primary = strings.ToLower(primary)
	if primary == "zh" {
		return ZhHant
	}
	for _, l := range Supported {
		if l == primary {
			return l
		}
	}
	return ""
}

// Or is Normalize with fallback for a language that is not supported.
func Or(tag, fallback string) string {
	if l := Normalize(tag); l != "" {
		return l
	}
	return fallback
}

// names is how a prompt names each language.
var names = map[string]string{
	ZhHant: "Traditional Chinese (zh-Hant, Taiwan usage)",
	En:     "English",
	Ja:     "Japanese",
	Ko:     "Korean",
	Vi:     "Vietnamese",
}

// Name is how a prompt names the language an AI writes in (an unknown one is Traditional Chinese).
func Name(tag string) string { return names[Or(tag, ZhHant)] }

// quotes are the marks each language puts around a name; languages not listed (en, vi) use “”.
var quotes = map[string][2]string{
	ZhHant: {"「", "」"},
	Ja:     {"「", "」"},
	Ko:     {"‘", "’"},
}

// Quote puts s in the language's quotation marks: 「結帳」, ‘결제’, “Checkout”.
func Quote(language, s string) string {
	q, ok := quotes[language]
	if !ok {
		q = [2]string{"“", "”"}
	}
	return q[0] + s + q[1]
}
